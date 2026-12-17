//go:build e2e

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

package vmsnapshot

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pxpool "github.com/sergelogvinov/go-proxmox-pool"
	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	"github.com/sergelogvinov/go-proxmox-rest/cluster"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
	proxmoxcsi "github.com/sergelogvinov/proxmox-csi-plugin/pkg/csi"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"
	"github.com/sergelogvinov/proxmox-csi-plugin/test/e2e/framework"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	dataFile = "/mnt/data"
	blobFile = "/mnt/blob"
)

// The Proxmox VE rules vm snapshots rely on. Each names the assertion that fails
// when a Proxmox VE release changes it.
const (
	pveDropsForeignDrive = "Proxmox VE drops a drive whose disk another VM owns, and frees nothing"
	pveDeletesRecord     = "Proxmox VE deletes a snapshot whose drive another VM owns"
	pveClonesSnapshot    = "Proxmox VE full-copies a snapshot's drive into a clone that owns it"
	pveNamesClone        = "Proxmox VE gives a clone the name it was asked for"
)

// TestVMSnapshotRestore covers VolumeSnapshots with snapshotType vm: the snapshot of a volume, the restore, the
// deletion order, the Proxmox VE rules above, and the refusal on a storage type that is not supported. It runs under any credentials that hold the role of the install guide.
func TestVMSnapshotRestore(t *testing.T) {
	t.Run("lvmthin", func(t *testing.T) { newRun(t, true).lvmthin() })

	t.Run("refused", func(t *testing.T) {
		r := newRun(t, false)
		before := r.snapshotVMs()
		r.workload("source", "1Gi")

		ctx, cancel := r.f.Context()
		defer cancel()

		r.createSnapshot(ctx, "refused", "source")

		// The helper returns at once when the VolumeSnapshot gets status.error, so a timeout or an API failure
		// does not carry the driver's message.
		_, err := framework.WaitForVolumeSnapshotReady(ctx, r.f.Client.Dynamic, r.f.Namespace, "refused", 2*time.Minute)
		require.ErrorContains(t, err, "does not support vm snapshots", "a vm snapshot on an unsupported storage type must be refused")
		require.Equal(t, before, r.snapshotVMs(), "the refused snapshot left a snapshot VM behind")
	})
}

// run is one subtest: its cluster, its classes and the VolumeSnapshotContent of each VolumeSnapshot.
type run struct {
	t         *testing.T
	f         *framework.Framework
	pool      *pxpool.ProxmoxPool
	class     string
	snapClass string
	contents  map[string]string
}

// newRun skips unless E2E_PROXMOX_CONFIG is set and E2E_STORAGECLASSES has a class
// on a local lvmthin storage (lvmthin true) or on any other (lvmthin false).
func newRun(t *testing.T, lvmthin bool) *run {
	t.Helper()

	r := &run{t: t, f: framework.New(t), contents: map[string]string{}}

	pool, err := framework.NewProxmoxPool(r.f.Config)
	require.NoError(t, err)

	if pool == nil {
		t.Skip("E2E_PROXMOX_CONFIG is not set")
	}

	r.pool = pool

	for _, name := range r.f.Config.StorageClasses {
		sc, err := r.f.Client.Clientset.StorageV1().StorageClasses().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			continue
		}

		for _, region := range pool.List() {
			st, err := r.client(region).Storage().Get(context.Background(), sc.Parameters["storage"])
			if err == nil && r.class == "" && (st.Type == "lvmthin") == lvmthin {
				r.class = name
			}
		}
	}

	if r.class == "" {
		t.Skipf("no class in E2E_STORAGECLASSES with lvmthin=%v", lvmthin)
	}

	r.snapClass = r.f.Namespace + "-vmsnap"
	vsc := framework.NewVolumeSnapshotClass(r.snapClass, proxmoxcsi.DriverName, map[string]string{"snapshotType": "vm"})

	_, err = r.f.Client.Dynamic.Resource(framework.VolumeSnapshotClassGVR).Create(context.Background(), vsc, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = r.f.Client.Dynamic.Resource(framework.VolumeSnapshotClassGVR).Delete(context.Background(), r.snapClass, metav1.DeleteOptions{}) //nolint:errcheck // cleanup
	})

	return r
}

func (r *run) lvmthin() {
	require := require.New(r.t)

	done := r.f.Step("starting pod source")
	source := r.workload("source", "1Gi")
	cl := r.client(source.Region())

	done()

	// The snapshot is crash-consistent, so the data is synced before it.
	r.f.Logf("writing first and %s to the source", blobFile)
	r.exec("source", "echo first > "+dataFile+" && dd if=/dev/urandom of="+blobFile+" bs=1M count=16 2>/dev/null && sync")
	blobSum := r.sum("source")

	// Snapshot s1. The holder VM keeps the record and no drive.
	snap := r.snapshot("s1", "source")

	holder, err := framework.VMSnapshotVMID(snap)
	require.NoError(err)

	cfg := r.vmConfig(cl, snap.Node(), holder)
	require.Empty(cfg.SCSI, pveDropsForeignDrive)
	require.Empty(cfg.Unused, pveDropsForeignDrive)
	require.Equal("first", r.read("source"), pveDropsForeignDrive)

	// Overwrite, then restore s1.
	r.f.Logf("writing second to the source")
	r.exec("source", "echo second > "+dataFile+" && sync")

	done = r.f.Step("restoring s1 into pod restore")
	restore := r.workload("restore", "2Gi", framework.NewVolumeSnapshotDataSource("s1"))

	done()
	require.Equal("first", r.read("restore"), pveClonesSnapshot)
	require.Equal(blobSum, r.sum("restore"), pveClonesSnapshot)

	// The restore asked for more than the snapshot holds, so the filesystem in the pod must have grown.
	kib, err := strconv.Atoi(strings.TrimSpace(r.exec("restore", "df -k /mnt | tail -1 | awk '{print $2}'")))
	require.NoError(err)
	require.Greater(kib, 3<<19, "the restored filesystem did not grow to the 2Gi request")

	restoreVM, err := framework.VMSnapshotRestoreVMID(restore)
	require.NoError(err)

	cfg = r.vmConfig(cl, restore.Node(), restoreVM)
	require.Equal(restore.RestoredPV(), cfg.Name, pveNamesClone)
	require.Len(cfg.SCSI, 1, pveClonesSnapshot)

	for _, drive := range cfg.SCSI {
		require.Equal(restore.VolID(), drive.File, pveClonesSnapshot)
	}

	// The source volume stays while s1 exists.
	require.Equal("second", r.read("source"), "the source pod must still read its data")

	sourcePV := r.deleteWorkload("source")

	// The context outlasts the 30 seconds it watches.
	never, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	require.Never(func() bool {
		_, err := r.f.Client.Clientset.CoreV1().PersistentVolumes().Get(never, sourcePV, metav1.GetOptions{})

		return apierrors.IsNotFound(err)
	}, 30*time.Second, 5*time.Second, "the volume was deleted while it has VM snapshots")

	// Delete s1. The holder VM no longer lists it, and has no drive. The source volume goes with it.
	r.deleteSnapshot("s1")

	ctx, cancel := r.f.Context()
	defer cancel()

	records, err := cl.Nodes(snap.Node()).Qemu().Snapshot().List(ctx, holder)
	require.NoError(err)

	for _, rec := range records {
		require.False(strings.HasSuffix(snap.Disk(), "@"+rec.Name), pveDeletesRecord)
	}

	cfg = r.vmConfig(cl, snap.Node(), holder)
	require.Empty(cfg.SCSI, pveDeletesRecord)
	require.Empty(cfg.Unused, pveDeletesRecord)
	require.Equal("first", r.read("restore"), "the restore must not depend on the deleted snapshot")

	goneCtx, goneCancel := r.f.Context()
	defer goneCancel()

	require.NoError(framework.WaitForPVGone(goneCtx, r.f.Client.Clientset, sourcePV, r.f.Config.Timeout), "the source volume was not deleted")

	// Delete the restore. Its VM goes with its PV.
	done = r.f.Step("deleting pod restore and its pvc")

	restorePV := r.deleteWorkload("restore")

	restoreCtx, restoreCancel := r.f.Context()
	defer restoreCancel()

	require.NoError(framework.WaitForPVGone(restoreCtx, r.f.Client.Clientset, restorePV, r.f.Config.Timeout), "the restored volume was not deleted")

	vmCtx, vmCancel := r.f.Context()
	defer vmCancel()

	require.Eventually(func() bool {
		exists, err := framework.GuestExists(vmCtx, cl, restoreVM)

		return err == nil && !exists
	}, r.f.Config.Timeout, 5*time.Second, "the restore VM is still there")
	done()
}

// vmConfig returns the current config of a plugin VM.
func (r *run) vmConfig(cl *proxmoxrest.Client, node string, vmID int) *qemu.Config {
	cfg, err := framework.VMConfig(context.Background(), cl, node, vmID)
	require.NoError(r.t, err)

	return cfg
}

func (r *run) client(region string) *proxmoxrest.Client {
	cl, err := r.pool.Get(region)
	require.NoError(r.t, err)

	return cl
}

// snapshotVMs counts the holder VMs of every cluster.
func (r *run) snapshotVMs() int {
	n := 0

	for _, name := range r.pool.List() {
		vms, err := r.pool.Cluster(name).List(context.Background(), pxpool.ResourceKindVM,
			pxpool.WithMatch(func(rs *cluster.Resource) (bool, error) {
				return rs.Name == proxmoxcsi.SnapshotVMName(rs.Node), nil
			}))
		require.NoError(r.t, err)

		n += len(vms)
	}

	return n
}

// workload creates a PVC of the size and a Pod that mounts it, waits for the Pod, and returns the PV's volume.
func (r *run) workload(name, size string, source ...*corev1.TypedLocalObjectReference) *volume.Volume {
	ctx, cancel := r.f.Context()
	defer cancel()

	opts := framework.PVCOptions{Name: name, Namespace: r.f.Namespace, StorageClass: r.class, Size: size}
	if len(source) > 0 {
		opts.DataSource = source[0]
	}

	_, err := r.f.Client.Clientset.CoreV1().PersistentVolumeClaims(r.f.Namespace).Create(ctx, framework.NewPVC(opts), metav1.CreateOptions{})
	require.NoError(r.t, err)

	pod := framework.NewPod(framework.PodOptions{Name: name, Namespace: r.f.Namespace, PVCName: name})
	if r.f.Config.NodeName != "" {
		pod.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": r.f.Config.NodeName}
	}

	_, err = r.f.Client.Clientset.CoreV1().Pods(r.f.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(r.t, err)

	_, err = framework.WaitForPodReady(ctx, r.f.Client.Clientset, r.f.Namespace, name, r.f.Config.Timeout)
	require.NoError(r.t, err, "pod %s never became ready", name)

	_, pv, err := framework.WaitForPVCBound(ctx, r.f.Client.Clientset, r.f.Namespace, name, r.f.Config.Timeout)
	require.NoError(r.t, err)
	require.Equal(r.t, proxmoxcsi.DriverName, pv.Spec.CSI.Driver)

	vol, err := volume.NewVolumeFromVolumeID(pv.Spec.CSI.VolumeHandle)
	require.NoError(r.t, err)

	return vol
}

// deleteWorkload deletes the Pod and the PVC of a workload and returns the name of the PV.
func (r *run) deleteWorkload(name string) string {
	ctx, cancel := r.f.Context()
	defer cancel()

	pvc, err := r.f.Client.Clientset.CoreV1().PersistentVolumeClaims(r.f.Namespace).Get(ctx, name, metav1.GetOptions{})
	require.NoError(r.t, err)
	require.NoError(r.t, r.f.Client.Clientset.CoreV1().Pods(r.f.Namespace).Delete(ctx, name, metav1.DeleteOptions{}))
	require.NoError(r.t, framework.WaitForPodGone(ctx, r.f.Client.Clientset, r.f.Namespace, name, r.f.Config.Timeout))
	require.NoError(r.t, r.f.Client.Clientset.CoreV1().PersistentVolumeClaims(r.f.Namespace).Delete(ctx, name, metav1.DeleteOptions{}))

	return pvc.Spec.VolumeName
}

// sum returns the checksum of the blob file in the pod.
func (r *run) sum(pod string) string {
	sum, _, _ := strings.Cut(r.exec(pod, "md5sum "+blobFile), " ")

	return sum
}

func (r *run) read(pod string) string {
	return strings.TrimSpace(r.exec(pod, "cat "+dataFile))
}

func (r *run) exec(pod, script string) string {
	ctx, cancel := r.f.Context()
	defer cancel()

	out, _, err := framework.ExecInPod(ctx, r.f.Client.RESTConfig, r.f.Client.Clientset, r.f.Namespace, pod, "alpine", []string{"sh", "-c", script}, nil)
	require.NoError(r.t, err, "exec in pod %s", pod)

	return out
}

func (r *run) createSnapshot(ctx context.Context, name, pvc string) {
	_, err := r.f.Client.Dynamic.Resource(framework.VolumeSnapshotGVR).Namespace(r.f.Namespace).
		Create(ctx, framework.NewVolumeSnapshot(name, r.f.Namespace, r.snapClass, pvc), metav1.CreateOptions{})
	require.NoError(r.t, err)
}

// snapshot creates a VolumeSnapshot of the PVC, waits for it, and returns its snapshot ID.
func (r *run) snapshot(name, pvc string) *volume.Volume {
	ctx, cancel := r.f.Context()
	defer cancel()

	r.createSnapshot(ctx, name, pvc)

	return r.awaitSnapshot(name)
}

// awaitSnapshot waits for a VolumeSnapshot and returns its snapshot ID.
func (r *run) awaitSnapshot(name string) *volume.Volume {
	ctx, cancel := r.f.Context()
	defer cancel()

	// A lock error shows in the snapshot's status until the snapshotter retries.
	var (
		st  *framework.VolumeSnapshotStatus
		err error
	)

	require.Eventually(r.t, func() bool {
		st, err = framework.WaitForVolumeSnapshotReady(ctx, r.f.Client.Dynamic, r.f.Namespace, name, 10*time.Second)

		return err == nil
	}, r.f.Config.Timeout, time.Second, "snapshot %s never became ready", name)

	r.contents[name] = st.BoundVolumeSnapshotContentName

	handle, err := framework.VolumeSnapshotContentHandle(ctx, r.f.Client.Dynamic, st.BoundVolumeSnapshotContentName)
	require.NoError(r.t, err)

	snap, err := volume.NewVolumeFromVolumeID(handle)
	require.NoError(r.t, err)

	return snap
}

func (r *run) deleteSnapshot(name string) {
	ctx, cancel := r.f.Context()
	defer cancel()

	require.NoError(r.t, r.f.Client.Dynamic.Resource(framework.VolumeSnapshotGVR).Namespace(r.f.Namespace).Delete(ctx, name, metav1.DeleteOptions{}))
	require.NoError(r.t, framework.WaitForVolumeSnapshotContentGone(ctx, r.f.Client.Dynamic, r.contents[name], r.f.Config.Timeout))
}
