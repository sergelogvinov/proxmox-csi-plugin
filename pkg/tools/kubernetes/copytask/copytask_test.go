/*
Copyright 2023 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package copytask_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/storage"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/kubernetes/copytask"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"
	testcluster "github.com/sergelogvinov/proxmox-csi-plugin/test/cluster"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testNamespace = "csi-proxmox"
	sourceID      = "cluster-1/pve-1/local-lvm/vm-9999-pvc-source"
	targetID      = "cluster-1/pve-1/local-lvm/vm-9999-pvc-target"
)

type fixture struct {
	fake    *fakeapi.Cluster
	cl      *proxmoxrest.Client
	kclient *fake.Clientset
	src     *volume.Volume
	dst     *volume.Volume
}

func newFixture(t *testing.T, opts ...fakeapi.ClusterOption) *fixture {
	t.Helper()

	cl := fakeapi.NewCluster(t, append([]fakeapi.ClusterOption{fakeapi.WithNodes("pve-1")}, opts...)...)
	cl.Node("pve-1").AddStorage("local-lvm", "lvm",
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-9999-pvc-source", Format: "raw", Size: 1 << 30}))

	src, err := volume.NewVolumeFromVolumeID(sourceID)
	require.NoError(t, err)

	dst, err := volume.NewVolumeFromVolumeID(targetID)
	require.NoError(t, err)

	return &fixture{fake: cl, cl: testcluster.NewTaskListClient(t, cl), kclient: fake.NewClientset(), src: src, dst: dst}
}

// requestCtx stands in for a CSI request that a copy outlasts.
func requestCtx(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	t.Cleanup(cancel)

	return ctx
}

func (f *fixture) targetListed(t *testing.T) bool {
	t.Helper()

	vols, err := f.cl.Nodes("pve-1").Storage().Content("local-lvm").List(t.Context(), nil)
	require.NoError(t, err)

	return slices.ContainsFunc(vols, func(v storage.Volume) bool { return v.VolID == "local-lvm:vm-9999-pvc-target" })
}

func (f *fixture) recorded(t *testing.T) bool {
	t.Helper()

	_, err := f.kclient.CoordinationV1().Leases(testNamespace).Get(t.Context(), copytask.LeaseName(f.dst), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}

	require.NoError(t, err)

	return true
}

func TestNamespace(t *testing.T) {
	t.Setenv("NAMESPACE", " kube-system\n")
	require.Equal(t, "kube-system", copytask.Namespace())
}

func TestLeaseName(t *testing.T) {
	f := newFixture(t)
	name := copytask.LeaseName(f.dst)

	require.Equal(t, name, copytask.LeaseName(f.dst), "the name is stable")
	require.NotEqual(t, name, copytask.LeaseName(f.src))
	require.LessOrEqual(t, len(name), 63)
	require.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, name)

	// CreateVolume returns the shared ID, without the zone, for shared and
	// replicated volumes: DeleteVolume must still find the Lease.
	shared, err := volume.NewVolumeFromVolumeID(f.dst.VolumeSharedID())
	require.NoError(t, err)
	require.Equal(t, name, copytask.LeaseName(shared))
}

func TestCopyRunningUntilDone(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	tr := copytask.New(f.kclient, testNamespace)
	require.True(t, tr.Recording())

	err := tr.Copy(requestCtx(t), f.cl, f.src, f.dst)
	require.ErrorIs(t, err, copytask.ErrRunning)
	require.True(t, f.targetListed(t), "proxmox lists the target while the copy runs")

	lease, err := f.kclient.CoordinationV1().Leases(testNamespace).Get(t.Context(), copytask.LeaseName(f.dst), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "true", lease.Labels[copytask.Label])
	require.Equal(t, sourceID, lease.Annotations[copytask.SourceAnnotation])
	require.Equal(t, targetID, lease.Annotations[copytask.TargetAnnotation])
	require.Equal(t, "pve-1", lease.Annotations[copytask.NodeAnnotation])

	running := f.fake.Tasks().Running()
	require.Len(t, running, 1)
	require.Equal(t, running[0], lease.Annotations[copytask.UPIDAnnotation])

	// A new Tracker, as after a controller restart, finds the copy.
	restarted := copytask.New(f.kclient, testNamespace)
	require.ErrorIs(t, restarted.Check(requestCtx(t), f.cl, f.dst), copytask.ErrRunning)

	f.fake.Tasks().Complete(running[0])

	require.NoError(t, restarted.Check(t.Context(), f.cl, f.dst))
	require.False(t, f.recorded(t), "a finished copy leaves no record")
	require.True(t, f.targetListed(t))
	require.NoError(t, restarted.Check(t.Context(), f.cl, f.dst), "no record, no copy")
}

func TestCopyFailed(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	tr := copytask.New(f.kclient, testNamespace)

	require.ErrorIs(t, tr.Copy(requestCtx(t), f.cl, f.src, f.dst), copytask.ErrRunning)

	upid := f.fake.Tasks().Running()[0]
	f.fake.Tasks().Fail(upid, "disk full")

	err := tr.Check(t.Context(), f.cl, f.dst)

	var failed *copytask.FailedError
	require.True(t, errors.As(err, &failed), "unexpected error: %v", err)
	require.Equal(t, targetID, failed.Target)
	require.Equal(t, upid, failed.UPID)
	require.Contains(t, failed.Reason, "disk full")
	require.False(t, f.recorded(t))
	require.False(t, f.targetListed(t))
}

func TestCopyFailedLeavesTarget(t *testing.T) {
	f := newFixture(t)
	f.fake.FailRequests("POST /nodes/{node}/storage/{storage}/content/{volume...}", fakeapi.AsFailedTask())

	tr := copytask.New(f.kclient, testNamespace)

	var failed *copytask.FailedError
	require.ErrorAs(t, tr.Copy(t.Context(), f.cl, f.src, f.dst), &failed)
	require.False(t, f.targetListed(t), "the target of a failed copy is removed")
	require.False(t, f.recorded(t))
}

func TestNotRecording(t *testing.T) {
	f := newFixture(t)
	tr := copytask.New(nil, "")
	require.False(t, tr.Recording())

	require.NoError(t, tr.Copy(t.Context(), f.cl, f.src, f.dst))
	require.True(t, f.targetListed(t))
	require.NoError(t, tr.Check(t.Context(), f.cl, f.dst))
	claim, err := tr.Lookup(t.Context(), f.dst)
	require.NoError(t, err)
	require.Nil(t, claim)
	require.NoError(t, tr.Forget(t.Context(), claim))
}

// failLeases makes every verb request on Leases fail until the returned
// func is called.
func (f *fixture) failLeases(verb string) (restore func()) {
	var restored atomic.Bool

	f.kclient.PrependReactor(verb, "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if restored.Load() {
			return false, nil, nil
		}

		return true, nil, errors.New("leases " + verb + " refused")
	})

	return func() { restored.Store(true) }
}

// A second caller copying into a target another caller has claimed, as
// two controllers racing, neither copies nor removes the first copy.
func TestCopyClaimedByAnother(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())

	first := copytask.New(f.kclient, testNamespace)
	require.ErrorIs(t, first.Copy(requestCtx(t), f.cl, f.src, f.dst), copytask.ErrRunning)

	running := f.fake.Tasks().Running()
	require.Len(t, running, 1)

	second := copytask.New(f.kclient, testNamespace)
	require.ErrorIs(t, second.Copy(t.Context(), f.cl, f.src, f.dst), copytask.ErrRunning)
	require.Equal(t, running, f.fake.Tasks().Running(), "the second caller must not start a copy")
	require.True(t, f.targetListed(t), "the second caller must not remove the first copy's target")

	lease, err := f.kclient.CoordinationV1().Leases(testNamespace).Get(t.Context(), copytask.LeaseName(f.dst), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, running[0], lease.Annotations[copytask.UPIDAnnotation], "the first copy keeps its record")
}

// claim records a copy into the fixture's target claimed at claimed,
// without its task, as a caller that ended before recording it leaves.
func (f *fixture) claim(t *testing.T, claimed time.Time) {
	t.Helper()

	at := metav1.NewMicroTime(claimed)
	lease := &coordinationv1.Lease{
		Name:        copytask.LeaseName(f.dst),
		Namespace:   testNamespace,
		Labels:      map[string]string{copytask.Label: "true"},
		Annotations: map[string]string{copytask.NodeAnnotation: "pve-1"},
		Spec:        coordinationv1.LeaseSpec{AcquireTime: &at},
	}

	_, err := f.kclient.CoordinationV1().Leases(testNamespace).Create(t.Context(), lease, metav1.CreateOptions{})
	require.NoError(t, err)
}

// startUnrecordedCopy starts a copy into the fixture's target behind the
// Tracker's back and returns its UPID.
func (f *fixture) startUnrecordedCopy(t *testing.T) string {
	t.Helper()

	task, err := f.cl.Nodes("pve-1").Storage().Content("local-lvm").Copy(t.Context(), "vm-9999-pvc-source", &storage.CopyOptions{Target: "vm-9999-pvc-target"})
	require.NoError(t, err)

	return task.UPID()
}

// A fresh claim without a task is a copy being started.
func TestCheckClaimStarting(t *testing.T) {
	f := newFixture(t)
	f.claim(t, time.Now())

	require.ErrorIs(t, copytask.New(f.kclient, testNamespace).Check(t.Context(), f.cl, f.dst), copytask.ErrRunning)
	require.True(t, f.recorded(t))
}

// An old claim without a task whose copy Proxmox still runs, as when the
// task could not be recorded or the copy request's answer was lost, is
// waited for: its target is not removed while Proxmox writes it.
func TestCheckClaimCopyRunning(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	f.claim(t, time.Now().Add(-2*time.Minute))
	upid := f.startUnrecordedCopy(t)

	tr := copytask.New(f.kclient, testNamespace)
	require.ErrorIs(t, tr.Check(t.Context(), f.cl, f.dst), copytask.ErrRunning)
	require.True(t, f.targetListed(t), "a target Proxmox may still write is kept")
	require.True(t, f.recorded(t))

	f.fake.Tasks().Complete(upid)

	// Once no copy runs, the copy cannot be told finished from failed:
	// the target goes, and the next attempt copies again.
	done := make(chan error, 1)

	go func() { done <- tr.Check(t.Context(), f.cl, f.dst) }()

	// The removal of the target runs as a task too.
	var err error

	require.Eventually(t, func() bool {
		select {
		case err = <-done:
			return true
		default:
			for _, upid := range f.fake.Tasks().Running() {
				f.fake.Tasks().Complete(upid)
			}

			return false
		}
	}, 10*time.Second, 10*time.Millisecond)

	var failed *copytask.FailedError
	require.ErrorAs(t, err, &failed)
	require.False(t, f.targetListed(t))
	require.False(t, f.recorded(t))
}

// An old claim without a task and no copy running is taken as failed: its
// target, which may be partial, goes.
func TestCheckClaimAbandoned(t *testing.T) {
	f := newFixture(t)

	require.NoError(t, copytask.New(nil, "").Copy(t.Context(), f.cl, f.src, f.dst))
	f.claim(t, time.Now().Add(-2*time.Minute))

	var failed *copytask.FailedError
	require.ErrorAs(t, copytask.New(f.kclient, testNamespace).Check(t.Context(), f.cl, f.dst), &failed)
	require.False(t, f.targetListed(t))
	require.False(t, f.recorded(t))
}

// A copy whose task could not be recorded is not reported as done while
// its claim stays: the next Check would take it as failed.
func TestCopyFinishedTaskNotRecorded(t *testing.T) {
	f := newFixture(t)
	restoreUpdate := f.failLeases("update")
	restoreDelete := f.failLeases("delete")

	tr := copytask.New(f.kclient, testNamespace)
	require.ErrorIs(t, tr.Copy(t.Context(), f.cl, f.src, f.dst), copytask.ErrRunning)
	require.True(t, f.recorded(t))

	restoreUpdate()
	restoreDelete()

	lease, err := f.kclient.CoordinationV1().Leases(testNamespace).Get(t.Context(), copytask.LeaseName(f.dst), metav1.GetOptions{})
	require.NoError(t, err)

	aged := metav1.NewMicroTime(time.Now().Add(-2 * time.Minute))
	lease.Spec.AcquireTime = &aged
	_, err = f.kclient.CoordinationV1().Leases(testNamespace).Update(t.Context(), lease, metav1.UpdateOptions{})
	require.NoError(t, err)

	// Its target was never reported as ready, so it goes, and the next
	// attempt copies again.
	var failed *copytask.FailedError
	require.ErrorAs(t, tr.Check(t.Context(), f.cl, f.dst), &failed)
	require.False(t, f.targetListed(t))
	require.NoError(t, tr.Copy(t.Context(), f.cl, f.src, f.dst))
	require.True(t, f.targetListed(t))
}

// The Lease name leaves out the zone: a delete of the same disk in another
// zone does not take the record of a copy into this one.
func TestLookupOtherZone(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	tr := copytask.New(f.kclient, testNamespace)

	require.ErrorIs(t, tr.Copy(requestCtx(t), f.cl, f.src, f.dst), copytask.ErrRunning)

	other, err := volume.NewVolumeFromVolumeID(f.dst.Region() + "/pve-2/" + f.dst.Storage() + "/" + f.dst.Disk())
	require.NoError(t, err)

	claim, err := tr.Lookup(t.Context(), other)
	require.NoError(t, err)
	require.Nil(t, claim)
}

// When the record cannot be created, no copy starts: an unrecorded copy
// would bring back the bug this package fixes.
func TestCopyRecordRefused(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	f.failLeases("create")

	err := copytask.New(f.kclient, testNamespace).Copy(t.Context(), f.cl, f.src, f.dst)
	require.Error(t, err)
	require.NotErrorIs(t, err, copytask.ErrRunning)
	require.Empty(t, f.fake.Tasks().Running(), "no copy starts")
	require.False(t, f.targetListed(t))
}

// A copy request answered with an error may have started the copy all the
// same: its claim stays, so a retry looks for the copy before trusting or
// removing the target.
func TestCopyRequestFailedKeepsClaim(t *testing.T) {
	f := newFixture(t)
	f.fake.FailRequests("POST /nodes/{node}/storage/{storage}/content/{volume...}")

	tr := copytask.New(f.kclient, testNamespace)
	require.Error(t, tr.Copy(t.Context(), f.cl, f.src, f.dst))
	require.True(t, f.recorded(t), "the claim stays")

	require.ErrorIs(t, tr.Check(t.Context(), f.cl, f.dst), copytask.ErrRunning)
}

// The chart's Role grants no patch on Leases: recording a copy must not
// need it.
func TestCopyWithoutLeasePatch(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	f.failLeases("patch")

	tr := copytask.New(f.kclient, testNamespace)
	require.ErrorIs(t, tr.Copy(requestCtx(t), f.cl, f.src, f.dst), copytask.ErrRunning)

	lease, err := f.kclient.CoordinationV1().Leases(testNamespace).Get(t.Context(), copytask.LeaseName(f.dst), metav1.GetOptions{})
	require.NoError(t, err)

	running := f.fake.Tasks().Running()
	require.Len(t, running, 1)
	require.Equal(t, running[0], lease.Annotations[copytask.UPIDAnnotation], "the task is recorded")

	f.fake.Tasks().Complete(running[0])
	require.NoError(t, tr.Check(t.Context(), f.cl, f.dst))
}

// A wait that ends while the task still runs never counts as a failure,
// however old the copy.
func TestCheckOldCopyRunning(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	tr := copytask.New(f.kclient, testNamespace)
	require.ErrorIs(t, tr.Copy(requestCtx(t), f.cl, f.src, f.dst), copytask.ErrRunning)

	lease, err := f.kclient.CoordinationV1().Leases(testNamespace).Get(t.Context(), copytask.LeaseName(f.dst), metav1.GetOptions{})
	require.NoError(t, err)

	old := metav1.NewMicroTime(time.Now().Add(-48 * time.Hour))
	lease.Spec.AcquireTime = &old
	_, err = f.kclient.CoordinationV1().Leases(testNamespace).Update(t.Context(), lease, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.ErrorIs(t, tr.Check(requestCtx(t), f.cl, f.dst), copytask.ErrRunning)
	require.True(t, f.targetListed(t))
	require.True(t, f.recorded(t))
}

// A finished copy is reported as finished even when its record cannot be
// dropped.
func TestCopyFinishedRecordNotDropped(t *testing.T) {
	f := newFixture(t)
	restore := f.failLeases("delete")

	// A record left could later be taken as failed, so the copy is not
	// reported as done yet.
	require.ErrorIs(t, copytask.New(f.kclient, testNamespace).Copy(t.Context(), f.cl, f.src, f.dst), copytask.ErrRunning)
	require.True(t, f.recorded(t), "the record stays behind")

	restore()

	require.NoError(t, copytask.New(f.kclient, testNamespace).Check(t.Context(), f.cl, f.dst), "the next check settles it")
	require.False(t, f.recorded(t))
	require.True(t, f.targetListed(t))
}

// A recorded task Proxmox no longer knows, its history pruned, has ended
// with its outcome lost: the copy is taken as failed and starts over.
func TestCheckTaskPruned(t *testing.T) {
	f := newFixture(t)
	tr := copytask.New(f.kclient, testNamespace)

	require.NoError(t, copytask.New(nil, "").Copy(t.Context(), f.cl, f.src, f.dst))
	f.claim(t, time.Now().Add(-2*time.Minute))
	f.setUPID(t, "UPID:pve-1:00000001:00000001:00000001:imgcopy::root@pam!fakeapi:")

	var failed *copytask.FailedError
	require.ErrorAs(t, tr.Check(t.Context(), f.cl, f.dst), &failed)
	require.False(t, f.targetListed(t))
	require.False(t, f.recorded(t))
}

// A task just started may briefly be unknown to Proxmox: a young record's
// unknown task is not taken as lost.
func TestCheckTaskUnknownYoung(t *testing.T) {
	f := newFixture(t)
	tr := copytask.New(f.kclient, testNamespace)

	require.NoError(t, copytask.New(nil, "").Copy(t.Context(), f.cl, f.src, f.dst))
	f.claim(t, time.Now())
	f.setUPID(t, "UPID:pve-1:00000001:00000001:00000001:imgcopy::root@pam!fakeapi:")

	require.ErrorIs(t, tr.Check(requestCtx(t), f.cl, f.dst), copytask.ErrRunning)
	require.True(t, f.targetListed(t))
	require.True(t, f.recorded(t))
}

// setUPID records upid as the task of the fixture's claim.
func (f *fixture) setUPID(t *testing.T, upid string) {
	t.Helper()

	lease, err := f.kclient.CoordinationV1().Leases(testNamespace).Get(t.Context(), copytask.LeaseName(f.dst), metav1.GetOptions{})
	require.NoError(t, err)

	lease.Annotations[copytask.UPIDAnnotation] = upid
	_, err = f.kclient.CoordinationV1().Leases(testNamespace).Update(t.Context(), lease, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// Lookup finds the record by the shared ID CreateVolume returns for shared
// and replicated volumes.
func TestForgetSharedID(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	tr := copytask.New(f.kclient, testNamespace)

	require.ErrorIs(t, tr.Copy(requestCtx(t), f.cl, f.src, f.dst), copytask.ErrRunning)

	shared, err := volume.NewVolumeFromVolumeID(f.dst.VolumeSharedID())
	require.NoError(t, err)

	claim, err := tr.Lookup(t.Context(), shared)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.NoError(t, tr.Forget(t.Context(), claim))
	require.False(t, f.recorded(t))
}

// A delete that found no record drops none, even when a copy claims the
// target before the delete ends.
func TestForgetNoClaim(t *testing.T) {
	f := newFixture(t, fakeapi.WithManualTasks())
	tr := copytask.New(f.kclient, testNamespace)

	claim, err := tr.Lookup(t.Context(), f.dst)
	require.NoError(t, err)
	require.Nil(t, claim)

	require.ErrorIs(t, tr.Copy(requestCtx(t), f.cl, f.src, f.dst), copytask.ErrRunning)

	require.NoError(t, tr.Forget(t.Context(), claim))
	require.True(t, f.recorded(t), "the later claim stays")
}

// A caller whose copy failed removes its target even when the copy's task
// could not be recorded: Proxmox's answer is the evidence.
func TestCopyFailedTaskNotRecorded(t *testing.T) {
	f := newFixture(t)
	f.fake.FailRequests("POST /nodes/{node}/storage/{storage}/content/{volume...}", fakeapi.AsFailedTask())

	var updates atomic.Int32

	f.kclient.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if updates.Add(1) == 1 {
			return true, nil, errors.New("leases update refused")
		}

		return false, nil, nil
	})

	var failed *copytask.FailedError
	require.ErrorAs(t, copytask.New(f.kclient, testNamespace).Copy(t.Context(), f.cl, f.src, f.dst), &failed)
	require.False(t, f.targetListed(t), "the failed copy's target is removed")
	require.False(t, f.recorded(t))
}

// Without records, a failed copy's target is left, as before copies were
// recorded: a disk of its name may be a later copy's.
func TestNotRecordingFailedLeavesTarget(t *testing.T) {
	f := newFixture(t)
	f.fake.FailRequests("POST /nodes/{node}/storage/{storage}/content/{volume...}", fakeapi.AsFailedTask())

	var failed *copytask.FailedError
	require.ErrorAs(t, copytask.New(nil, "").Copy(t.Context(), f.cl, f.src, f.dst), &failed)
	require.True(t, f.targetListed(t))
}

// A copy that finished is not reported as done while a record of a later
// copy, which may write the target, stands in its place.
func TestCopyFinishedRecordReplaced(t *testing.T) {
	f := newFixture(t)
	f.failLeases("update")

	var replaced atomic.Bool

	f.kclient.PrependReactor("delete", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if replaced.Swap(true) {
			return false, nil, nil
		}

		// Another caller took the claim as failed and claimed the target.
		lease, err := f.kclient.Tracker().Get(coordinationv1.SchemeGroupVersion.WithResource("leases"), testNamespace, copytask.LeaseName(f.dst))
		require.NoError(t, err)

		other := lease.(*coordinationv1.Lease).DeepCopy()
		other.Annotations[copytask.ClaimAnnotation] = "later-copy"
		require.NoError(t, f.kclient.Tracker().Update(coordinationv1.SchemeGroupVersion.WithResource("leases"), other, testNamespace))

		return true, nil, apierrors.NewNotFound(coordinationv1.Resource("leases"), lease.(*coordinationv1.Lease).Name)
	})

	require.ErrorIs(t, copytask.New(f.kclient, testNamespace).Copy(t.Context(), f.cl, f.src, f.dst), copytask.ErrRunning)
}
