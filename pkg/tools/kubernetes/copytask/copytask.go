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

// Package copytask copies Proxmox volumes and tells a retry whether the
// copy has ended.
//
// Proxmox lists a copy's target before the copy has written it. A CSI
// request that outlasts its sidecar timeout is retried, and the retry must
// not take a listed target for a finished copy. A Tracker records every
// copy it starts in a Kubernetes Lease, one per target, holding the copy's
// Proxmox task ID. The record outlives the request, a controller restart
// and a leader change, so Check can ask Proxmox about the task.
package copytask

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/storage"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/tasks"
	toolsproxmox "github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/proxmox"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	// waitTimeout caps how long one call waits for a copy. A copy that
	// runs longer keeps running in Proxmox, and a later Check picks it up.
	waitTimeout = 4 * time.Minute
	// pollInterval is how often a waiting call polls the copy.
	pollInterval = 5 * time.Second
	// cleanupTimeout caps settling a copy after its call has ended.
	cleanupTimeout = time.Minute
	// claimTimeout is how long a copy claimed without a recorded task is
	// taken as starting, while its caller sends the copy request and
	// records the task. Past it, Check looks for the copy in Proxmox.
	claimTimeout = time.Minute
	// clockSkew is how far the controller's clock may be ahead of a
	// Proxmox node's, when looking for copies started after a claim.
	clockSkew = 5 * time.Minute
	// copyTaskType is the Proxmox task type of a storage content copy.
	copyTaskType = "imgcopy"

	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// ErrRunning is returned while a copy is still running. The caller should
// retry later.
var ErrRunning = errors.New("copy is still running")

// FailedError is returned when Proxmox reports a copy failed. Its target
// has been removed, so the next attempt copies again.
type FailedError struct {
	// Target is the volume ID the copy wrote to.
	Target string
	// UPID is the Proxmox task ID of the copy.
	UPID string
	// Reason is the task's exit status.
	Reason string
}

func (e *FailedError) Error() string {
	return fmt.Sprintf("failed to copy disk to %s, exit status: %s", e.Target, e.Reason)
}

// Claim identifies one recorded copy into a target, as found by Lookup.
type Claim struct {
	rec *record
}

// Tracker starts volume copies and checks on them.
type Tracker struct {
	records *leases
}

// New returns a Tracker that records copies as Leases in namespace. When
// kclient is nil or namespace is empty, copies are not recorded: Check
// then always reports no copy, as before copies were recorded. A Tracker
// that records copies never starts one it cannot record.
func New(kclient kubernetes.Interface, namespace string) *Tracker {
	t := &Tracker{}
	if kclient != nil && namespace != "" {
		t.records = &leases{kclient: kclient, namespace: namespace}
	}

	return t
}

// Recording reports whether copies are recorded.
func (t *Tracker) Recording() bool {
	return t.records != nil
}

// Namespace returns the namespace the controller runs in: the NAMESPACE
// environment variable, else the service account's namespace, else "".
func Namespace() string {
	if ns := strings.TrimSpace(os.Getenv("NAMESPACE")); ns != "" {
		return ns
	}

	if data, err := os.ReadFile(serviceAccountNamespaceFile); err == nil {
		return strings.TrimSpace(string(data))
	}

	return ""
}

// Copy copies src to dst, recording the copy so that Check finds it. It
// returns nil when the copy has ended, ErrRunning when it still runs as
// ctx ends or another caller is already copying into dst, and a
// *FailedError when it failed.
func (t *Tracker) Copy(ctx context.Context, cl *proxmoxrest.Client, src, dst *volume.Volume) error {
	if src.Node() == "" {
		return errors.New("node is required")
	}

	if strings.Contains(dst.Disk(), ".qcow2") {
		return errors.New("volume disk must not be qcow2 format")
	}

	rec := &record{
		target:  dst,
		source:  src.VolumeID(),
		node:    src.Node(),
		started: time.Now(),
	}

	// Claim the target before starting the copy, so two callers never copy
	// into it at once, and a failure of one never removes the other's.
	if err := t.records.claim(ctx, rec); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("volume %s is not yet available: another copy into it is recorded: %w", dst.VolumeID(), ErrRunning)
		}

		// An unrecorded copy is what this package exists to prevent: a
		// retry would take its target for a finished copy.
		return fmt.Errorf("failed to record copy into %s: %w", dst.VolumeID(), err)
	}

	opts := &storage.CopyOptions{
		Target: dst.Disk(),
	}

	if src.Node() != dst.Node() && dst.Node() != "" {
		opts.TargetNode = dst.Node()
	}

	task, err := cl.Nodes(src.Node()).Storage().Content(src.Storage()).Copy(ctx, src.Disk(), opts)
	if err != nil {
		// The request may have reached Proxmox and started the copy, its
		// answer lost. Keep the claim: Check looks for the copy in Proxmox
		// before it trusts or removes the target.
		return fmt.Errorf("failed to copy volume: %v, opts=%+v", err, opts)
	}

	rec.upid = task.UPID()

	if err := t.records.setTask(ctx, rec); err != nil {
		// The claim stays without its task: Check looks for the copy in
		// Proxmox, as for a request whose answer was lost.
		klog.ErrorS(err, "copytask: failed to record copy task", "volumeID", dst.VolumeID(), "upid", rec.upid)
	}

	klog.V(4).InfoS("copytask: copy started", "sourceID", rec.source, "volumeID", dst.VolumeID(), "upid", rec.upid)

	return t.wait(ctx, cl, rec)
}

// Check reports whether a copy into dst recorded by Copy has ended. It
// returns nil when there is no record or the copy succeeded, so dst can
// be used; ErrRunning while the copy runs; and a *FailedError when it
// failed, or was claimed without a recorded task and no copy runs.
//
// A caller that finds dst listed without having copied into it calls
// Check again after reading dst: a copy claimed in between is recorded
// before Proxmox lists its target, so the second Check sees it.
func (t *Tracker) Check(ctx context.Context, cl *proxmoxrest.Client, dst *volume.Volume) error {
	rec, err := t.records.get(ctx, dst)
	if err != nil {
		return fmt.Errorf("failed to check copy into %s: %w", dst.VolumeID(), err)
	}

	if rec == nil {
		return nil
	}

	if rec.reservedByOther("") {
		return fmt.Errorf("volume %s is not yet available: a failed copy into it is being removed: %w", dst.VolumeID(), ErrRunning)
	}

	if rec.upid == "" {
		return t.checkClaim(ctx, cl, rec)
	}

	klog.V(4).InfoS("copytask: found copy", "volumeID", dst.VolumeID(), "upid", rec.upid, "node", rec.node)

	return t.wait(ctx, cl, rec)
}

// copyRunning returns the UPID of a copy running on node that started at
// or after since, or "" when there is none.
func copyRunning(ctx context.Context, cl *proxmoxrest.Client, node string, since time.Time) (string, error) {
	list, err := cl.Nodes(node).Tasks().List(ctx, &tasks.ListOptions{
		Source:     tasks.SourceActive,
		TypeFilter: copyTaskType,
		Since:      since.Unix(),
	})
	if err != nil {
		return "", err
	}

	for _, e := range list {
		if e.Type == copyTaskType && e.EndTime == 0 && e.StartTime >= since.Unix() {
			return e.UPID, nil
		}
	}

	return "", nil
}

// Lookup returns the claim of the copy recorded for dst, or nil when none
// is. A caller about to delete dst looks it up first, and passes it to
// Forget once dst is gone.
func (t *Tracker) Lookup(ctx context.Context, dst *volume.Volume) (*Claim, error) {
	rec, err := t.records.get(ctx, dst)
	if err != nil {
		return nil, fmt.Errorf("failed to look up copy record of %s: %w", dst.VolumeID(), err)
	}

	if rec == nil {
		return nil, nil
	}

	// The Lease name leaves out the zone: a record of the same disk in
	// another zone is not dst's.
	if dst.Zone() != "" && rec.target.Zone() != "" && rec.target.VolumeID() != dst.VolumeID() {
		return nil, nil
	}

	return &Claim{rec: rec}, nil
}

// Forget drops the record of claim, once its target is deleted. It drops
// nothing when claim is nil, when the record was replaced by a later
// copy's claim since Lookup, or while another caller holds the target to
// remove a failed copy: that caller drops the record when it is done.
func (t *Tracker) Forget(ctx context.Context, claim *Claim) error {
	if claim == nil {
		return nil
	}

	// A caller of Forget holds no reservation of its own.
	rec := *claim.rec
	rec.discardID = ""

	if err := t.records.settle(ctx, &rec); err != nil {
		return fmt.Errorf("failed to delete copy record of %s: %w", rec.target.VolumeID(), err)
	}

	return nil
}

// checkClaim settles a copy claimed without a recorded task: its caller
// is still starting it, its copy request answered with an error, or its
// caller could not record the task. While Proxmox runs a copy that could
// be it, the copy is taken as running. Once none runs, the copy cannot be
// told finished from failed, so it is taken as failed and its target is
// removed. That never removes a target reported as ready: Copy does not
// report a copy without a recorded task as done until its claim is gone.
//
// Proxmox lists only the tasks the caller may see: a copy started with
// another API token may run unseen. Removing its target then makes that
// copy fail, or fails itself while the disk is in use; either way the
// next attempt copies again, and no partial target is reported as ready.
func (t *Tracker) checkClaim(ctx context.Context, cl *proxmoxrest.Client, rec *record) error {
	dst := rec.target

	if rec.started.IsZero() || time.Since(rec.started) < claimTimeout {
		return fmt.Errorf("volume %s is not yet available: a copy into it is starting: %w", dst.VolumeID(), ErrRunning)
	}

	node := rec.node
	if node == "" {
		node = dst.Node()
	}

	running, err := copyRunning(ctx, cl, node, rec.started.Add(-clockSkew))
	if err != nil {
		return fmt.Errorf("failed to look for copies into %s on node %s: %w", dst.VolumeID(), node, err)
	}

	if running != "" {
		// Proxmox does not name a copy's target, so any copy started since
		// the claim may be this one: wait for it.
		klog.V(3).InfoS("copytask: copy claimed without a task, a copy is running", "volumeID", dst.VolumeID(), "node", node, "upid", running)

		return fmt.Errorf("volume %s is not yet available: a copy on node %s is running: %w", dst.VolumeID(), node, ErrRunning)
	}

	klog.InfoS("copytask: copy claimed without a task and none is running, starting over", "volumeID", dst.VolumeID(), "started", rec.started)

	return t.discard(ctx, cl, rec, &FailedError{Target: dst.VolumeID(), Reason: "copy task was not recorded and no copy is running"})
}

// wait waits for the copy rec and settles its record: dropped when the
// copy succeeds, and dropped with the target when the copy fails. Only a
// task Proxmox reports as failed counts as failed: when the wait ends
// otherwise, the copy may still run.
func (t *Tracker) wait(ctx context.Context, cl *proxmoxrest.Client, rec *record) error {
	dst := rec.target

	err := cl.Nodes(rec.node).Tasks().Wait(ctx, rec.upid, &tasks.WaitOptions{PollInterval: pollInterval, Timeout: waitTimeout})

	// The call may have ended while waiting: settle the copy anyway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	if err == nil {
		klog.V(4).InfoS("copytask: copy finished", "volumeID", dst.VolumeID(), "upid", rec.upid)

		if ferr := t.records.settle(ctx, rec); ferr != nil {
			klog.ErrorS(ferr, "copytask: failed to drop the record of a finished copy", "volumeID", dst.VolumeID(), "upid", rec.upid)
		}

		// A record left may be taken as failed by a later Check, without
		// its task or once Proxmox has pruned the task, which removes the
		// target: report the copy as done only once the record is gone. A
		// record left may also be a later copy's, writing the target.
		current, gerr := t.records.get(ctx, dst)
		if gerr != nil || current != nil {
			return fmt.Errorf("volume %s is not yet available: the record of its finished copy %s could not be dropped: %w", dst.VolumeID(), rec.upid, ErrRunning)
		}

		return nil
	}

	if failed, ok := errors.AsType[*tasks.FailedError](err); ok {
		klog.ErrorS(err, "copytask: copy failed", "volumeID", dst.VolumeID(), "upid", rec.upid)

		return t.discard(ctx, cl, rec, &FailedError{Target: dst.VolumeID(), UPID: rec.upid, Reason: failed.ExitStatus})
	}

	// Proxmox prunes its task history: a task it no longer knows has
	// ended, and its outcome is lost. A task just started may briefly be
	// unknown too, so only an old record's task is taken as lost.
	if t.taskLost(ctx, cl, rec) {
		klog.InfoS("copytask: copy task is no longer known to Proxmox, starting over", "volumeID", dst.VolumeID(), "upid", rec.upid, "started", rec.started)

		return t.discard(ctx, cl, rec, &FailedError{Target: dst.VolumeID(), UPID: rec.upid, Reason: "copy task is no longer known to Proxmox"})
	}

	klog.V(3).InfoS("copytask: copy is still running", "volumeID", dst.VolumeID(), "upid", rec.upid, "reason", err)

	return fmt.Errorf("volume %s is not yet available: task %s: %w", dst.VolumeID(), rec.upid, ErrRunning)
}

// taskLost reports whether Proxmox no longer knows the task of rec, a
// record past claimTimeout.
func (t *Tracker) taskLost(ctx context.Context, cl *proxmoxrest.Client, rec *record) bool {
	if rec.started.IsZero() || time.Since(rec.started) < claimTimeout {
		return false
	}

	_, err := cl.Nodes(rec.node).Tasks().Status(ctx, rec.upid)

	return proxmoxrest.IsNotFound(err)
}

// discard removes what the failed copy rec left behind, its target then
// its record, and returns failed. The target is reserved first and stays
// reserved until the record is dropped, so no later copy can claim it
// while it is being removed. When the record is no longer rec's, another
// caller has settled the copy, or a later copy has claimed the target:
// neither is touched. When another caller holds the target for removal,
// discard waits for it, returning ErrRunning.
func (t *Tracker) discard(ctx context.Context, cl *proxmoxrest.Client, rec *record, failed *FailedError) error {
	dst := rec.target

	res, err := t.records.reserve(ctx, rec)
	if err != nil {
		return fmt.Errorf("failed to reserve volume %s left by a failed copy: %w", dst.VolumeID(), err)
	}

	switch res {
	case settled:
		klog.V(3).InfoS("copytask: failed copy already settled", "volumeID", dst.VolumeID(), "upid", rec.upid)

		return failed
	case busy:
		return fmt.Errorf("volume %s is not yet available: a failed copy into it is being removed: %w", dst.VolumeID(), ErrRunning)
	case reserved:
	}

	listed, err := hasVolume(ctx, cl, dst)
	if err != nil {
		return fmt.Errorf("failed to check volume %s left by a failed copy: %w", dst.VolumeID(), err)
	}

	if listed {
		if err := toolsproxmox.DeleteStorageVolume(ctx, cl, dst.Node(), dst.Storage(), dst.Disk()); err != nil {
			return fmt.Errorf("failed to delete volume %s left by a failed copy: %w", dst.VolumeID(), err)
		}
	}

	// The target is gone: a record left behind is settled by a later
	// Check, once the reservation has expired, which finds the task failed
	// and nothing to remove.
	if err := t.records.settle(ctx, rec); err != nil {
		klog.ErrorS(err, "copytask: failed to drop the record of a failed copy", "volumeID", dst.VolumeID(), "upid", rec.upid)
	}

	return failed
}

// hasVolume reports whether vol's storage lists vol.
func hasVolume(ctx context.Context, cl *proxmoxrest.Client, vol *volume.Volume) (bool, error) {
	contents, err := cl.Nodes(vol.Node()).Storage().Content(vol.Storage()).List(ctx, nil)
	if err != nil {
		if proxmoxrest.IsNotFound(err) {
			return false, nil
		}

		return false, err
	}

	for i := range contents {
		if contents[i].VolID == vol.VolID() {
			return true, nil
		}
	}

	return false, nil
}
