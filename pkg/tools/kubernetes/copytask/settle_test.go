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

package copytask

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/storage"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A caller still holding the record of an old, failed copy settles it after
// the target was deleted and claimed again, as when DeleteVolume and a new
// CreateVolume run while it waits, or another caller settled the copy and
// a retry claimed the target. It must touch neither the new claim nor the
// new copy's target.
func TestSettleStaleRecord(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve-1"))
	cl.Node("pve-1").AddStorage("local-lvm", "lvm",
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-9999-pvc-target", Format: "raw", Size: 1 << 30}))
	client := cl.Client(t)

	dst, err := volume.NewVolumeFromVolumeID("cluster-1/pve-1/local-lvm/vm-9999-pvc-target")
	require.NoError(t, err)

	tr := New(fake.NewClientset(), "csi-proxmox")
	ctx := t.Context()

	old := &record{target: dst, node: "pve-1", upid: "UPID:old", started: time.Now()}
	require.NoError(t, tr.records.claim(ctx, old))

	// The target is deleted and claimed again by a new copy.
	claim, err := tr.Lookup(ctx, dst)
	require.NoError(t, err)
	require.NoError(t, tr.Forget(ctx, claim))

	current := &record{target: dst, node: "pve-1", started: time.Now()}
	require.NoError(t, tr.records.claim(ctx, current))

	failed := &FailedError{Target: dst.VolumeID(), UPID: old.upid, Reason: "old copy failed"}
	require.ErrorIs(t, tr.discard(ctx, client, old, failed), failed)
	require.NoError(t, tr.records.settle(ctx, old))

	rec, err := tr.records.get(ctx, dst)
	require.NoError(t, err)
	require.NotNil(t, rec, "the new claim stays")
	require.Equal(t, current.claimID, rec.claimID)

	vols, err := client.Nodes("pve-1").Storage().Content("local-lvm").List(ctx, nil)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(vols, func(v storage.Volume) bool { return v.VolID == "local-lvm:vm-9999-pvc-target" }),
		"the new copy's target stays")

	// The current record still settles.
	require.NoError(t, tr.records.settle(ctx, current))

	rec, err = tr.records.get(ctx, dst)
	require.NoError(t, err)
	require.Nil(t, rec)
}

// While a caller holds the target to remove a failed copy, no later copy
// can claim it, a delete that looked the record up drops nothing, and a
// retry waits; once the holder is done, the record is gone.
func TestDiscardReservation(t *testing.T) {
	cl := fakeapi.NewCluster(t, fakeapi.WithNodes("pve-1"))
	cl.Node("pve-1").AddStorage("local-lvm", "lvm",
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-9999-pvc-source", Format: "raw", Size: 1 << 30}),
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:vm-9999-pvc-target", Format: "raw", Size: 1 << 30}))
	client := cl.Client(t)

	src, err := volume.NewVolumeFromVolumeID("cluster-1/pve-1/local-lvm/vm-9999-pvc-source")
	require.NoError(t, err)

	dst, err := volume.NewVolumeFromVolumeID("cluster-1/pve-1/local-lvm/vm-9999-pvc-target")
	require.NoError(t, err)

	tr := New(fake.NewClientset(), "csi-proxmox")
	ctx := t.Context()

	failed := &record{target: dst, node: "pve-1", upid: "UPID:failed", started: time.Now()}
	require.NoError(t, tr.records.claim(ctx, failed))

	claim, err := tr.Lookup(ctx, dst)
	require.NoError(t, err)

	res, err := tr.records.reserve(ctx, failed)
	require.NoError(t, err)
	require.Equal(t, reserved, res)

	other := &record{target: dst, claimID: failed.claimID, upid: failed.upid}
	res, err = tr.records.reserve(ctx, other)
	require.NoError(t, err)
	require.Equal(t, busy, res, "one holder at a time")

	require.NoError(t, tr.Forget(ctx, claim))

	rec, err := tr.records.get(ctx, dst)
	require.NoError(t, err)
	require.NotNil(t, rec, "a delete leaves a held record to its holder")

	require.ErrorIs(t, tr.Check(ctx, client, dst), ErrRunning)
	require.ErrorIs(t, tr.Copy(ctx, client, src, dst), ErrRunning, "no copy claims a held target")

	require.NoError(t, tr.records.settle(ctx, failed))

	rec, err = tr.records.get(ctx, dst)
	require.NoError(t, err)
	require.Nil(t, rec, "the holder drops the record")
}

// A holder that went away does not block the target for good.
func TestDiscardReservationExpires(t *testing.T) {
	dst, err := volume.NewVolumeFromVolumeID("cluster-1/pve-1/local-lvm/vm-9999-pvc-target")
	require.NoError(t, err)

	tr := New(fake.NewClientset(), "csi-proxmox")
	ctx := t.Context()

	rec := &record{target: dst, node: "pve-1", upid: "UPID:failed", started: time.Now()}
	require.NoError(t, tr.records.claim(ctx, rec))

	res, err := tr.records.reserve(ctx, rec)
	require.NoError(t, err)
	require.Equal(t, reserved, res)

	// Age the reservation past reserveTimeout.
	lease := rec.lease.DeepCopy()
	lease.Annotations[DiscardTimeAnnotation] = time.Now().Add(-reserveTimeout - time.Minute).UTC().Format(time.RFC3339)
	_, err = tr.records.kclient.CoordinationV1().Leases("csi-proxmox").Update(ctx, lease, metav1.UpdateOptions{})
	require.NoError(t, err)

	other := &record{target: dst, claimID: rec.claimID, upid: rec.upid}
	res, err = tr.records.reserve(ctx, other)
	require.NoError(t, err)
	require.Equal(t, reserved, res, "an expired reservation is taken over")
}

// A record whose task was recorded since it was read is not settled on
// the strength of the old read.
func TestSettleTaskRecordedMeanwhile(t *testing.T) {
	dst, err := volume.NewVolumeFromVolumeID("cluster-1/pve-1/local-lvm/vm-9999-pvc-target")
	require.NoError(t, err)

	tr := New(fake.NewClientset(), "csi-proxmox")
	ctx := t.Context()

	starting := &record{target: dst, node: "pve-1", started: time.Now()}
	require.NoError(t, tr.records.claim(ctx, starting))

	read, err := tr.records.get(ctx, dst)
	require.NoError(t, err)
	require.Empty(t, read.upid)

	starting.upid = "UPID:started"
	require.NoError(t, tr.records.setTask(ctx, starting))

	require.NoError(t, tr.records.settle(ctx, read))

	res, err := tr.records.reserve(ctx, read)
	require.NoError(t, err)
	require.Equal(t, settled, res)

	rec, err := tr.records.get(ctx, dst)
	require.NoError(t, err)
	require.NotNil(t, rec, "the record with its task stays")
	require.Equal(t, "UPID:started", rec.upid)
}

// A record of a zone-free target keeps the target's node: a failed copy's
// cleanup addresses the node the copy ran on.
func TestRecordSharedTargetNode(t *testing.T) {
	dst, err := volume.NewVolumeFromVolumeID("cluster-1//rbd/vm-9999-snap-shared")
	require.NoError(t, err)
	dst.SetNode("pve-2")

	tr := New(fake.NewClientset(), "csi-proxmox")
	require.NoError(t, tr.records.claim(t.Context(), &record{target: dst, node: "pve-2", started: time.Now()}))

	handle, err := volume.NewVolumeFromVolumeID(dst.VolumeID())
	require.NoError(t, err)

	rec, err := tr.records.get(t.Context(), handle)
	require.NoError(t, err)
	require.Equal(t, "pve-2", rec.target.Node())
}

// A zone label may differ from its Proxmox node name in case. The record
// holds the target's volume ID, whose zone is the label: a reloaded record
// keeps the node the caller resolved, so the target is handled on the node
// that holds it.
func TestRecordZoneLabelKeepsCallerNode(t *testing.T) {
	dst, err := volume.NewVolumeFromVolumeID("cluster-1/PVE-1/local-lvm/vm-9999-snap-label")
	require.NoError(t, err)
	dst.SetNode("pve-1")

	tr := New(fake.NewClientset(), "csi-proxmox")
	require.NoError(t, tr.records.claim(t.Context(), &record{target: dst, node: "pve-1", started: time.Now()}))

	handle, err := volume.NewVolumeFromVolumeID(dst.VolumeID())
	require.NoError(t, err)
	handle.SetNode("pve-1")

	rec, err := tr.records.get(t.Context(), handle)
	require.NoError(t, err)
	require.Equal(t, "pve-1", rec.target.Node())
	require.Equal(t, "PVE-1", rec.target.Zone())
}

// The Lease name leaves out the zone: a caller for the same disk in another
// zone does not move the recorded target to its own node.
func TestRecordOtherZoneKeepsRecordedNode(t *testing.T) {
	dst, err := volume.NewVolumeFromVolumeID("cluster-1/pve-2/local-lvm/vm-9999-snap-zone")
	require.NoError(t, err)

	tr := New(fake.NewClientset(), "csi-proxmox")
	require.NoError(t, tr.records.claim(t.Context(), &record{target: dst, node: "pve-2", started: time.Now()}))

	other, err := volume.NewVolumeFromVolumeID("cluster-1/pve-1/local-lvm/vm-9999-snap-zone")
	require.NoError(t, err)

	rec, err := tr.records.get(t.Context(), other)
	require.NoError(t, err)
	require.Equal(t, "pve-2", rec.target.Zone())
	require.Equal(t, "pve-2", rec.target.Node())
}
