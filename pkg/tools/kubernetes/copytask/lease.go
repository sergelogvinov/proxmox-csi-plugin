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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
)

const (
	// domain prefixes the label and annotations. It is the CSI driver name,
	// which this package cannot import without an import cycle.
	domain = "csi.proxmox.sinextra.dev"

	// Label marks a Lease as a copy record.
	Label = domain + "/copy-task"
	// UPIDAnnotation holds the Proxmox task ID (UPID) of the copy.
	UPIDAnnotation = domain + "/copy-upid"
	// NodeAnnotation holds the Proxmox node the copy was started on.
	NodeAnnotation = domain + "/copy-node"
	// SourceAnnotation holds the volume ID the copy reads from.
	SourceAnnotation = domain + "/copy-source"
	// TargetAnnotation holds the volume ID the copy writes to.
	TargetAnnotation = domain + "/copy-target"
	// ClaimAnnotation holds a random ID telling one claim of a target apart
	// from a later one.
	ClaimAnnotation = domain + "/copy-claim"
	// DiscardAnnotation holds a random ID reserving the target for the
	// removal of what a failed copy left behind.
	DiscardAnnotation = domain + "/copy-discard"
	// DiscardTimeAnnotation holds when the target was reserved for removal.
	DiscardTimeAnnotation = domain + "/copy-discard-time"

	leasePrefix = "proxmox-csi-copy-"

	// reserveTimeout is how long a reservation for removal holds. Past it,
	// its holder is taken as gone and another caller may take it over.
	reserveTimeout = 2 * cleanupTimeout
)

// reservation is the outcome of reserving a target for removal.
type reservation int

const (
	// reserved: the caller holds the target until it settles the record.
	reserved reservation = iota
	// settled: the record is no longer the caller's; leave the target.
	settled
	// busy: another caller holds the target for removal.
	busy
)

// LeaseName returns the name of the Lease recording a copy into vol.
//
// The name is derived from vol's shared ID, which leaves out the zone:
// CreateVolume returns that ID for shared and replicated volumes, so a
// later DeleteVolume must find the same Lease without knowing the zone.
// Disk names are unique per storage (they carry the PVC or snapshot UID),
// so the zone is not needed to tell copies apart. Volume IDs hold
// characters a name cannot, so the name carries a hash.
func LeaseName(vol *volume.Volume) string {
	sum := sha256.Sum256([]byte(vol.VolumeSharedID()))

	return leasePrefix + hex.EncodeToString(sum[:])[:32]
}

// record is one recorded copy. upid is empty while the copy is claimed
// but its Proxmox task is not recorded yet.
type record struct {
	target  *volume.Volume
	source  string
	node    string
	upid    string
	started time.Time

	// taskSaved reports whether upid is stored in the Lease: it is not
	// while the copy is claimed, or when recording the task failed.
	taskSaved bool
	// claimID tells this record apart from a later one for the same target.
	claimID string
	// discardID is set while a caller holds the target for removal, and
	// discardAt is when it reserved it.
	discardID string
	discardAt time.Time
	// lease is the Lease holding the record, when known.
	lease *coordinationv1.Lease
}

// savedUPID returns the task the Lease holds for rec, as far as rec knows.
func (r *record) savedUPID() string {
	if !r.taskSaved {
		return ""
	}

	return r.upid
}

// reservedByOther reports whether rec, as read from its Lease, is held for
// removal by a caller other than the holder of discardID.
func (r *record) reservedByOther(discardID string) bool {
	return r.discardID != "" && r.discardID != discardID && time.Since(r.discardAt) < reserveTimeout
}

// uid returns the UID of the Lease holding rec, or "" when unknown.
func (r *record) uid() types.UID {
	if r.lease == nil {
		return ""
	}

	return r.lease.UID
}

// leases keeps copy records as Leases in one namespace. Every method of a
// nil *leases does nothing.
//
// Only get, list, create, update and delete are used: the chart's Role
// grants no other verb on Leases.
type leases struct {
	kclient   kubernetes.Interface
	namespace string
}

func (l *leases) get(ctx context.Context, target *volume.Volume) (*record, error) {
	if l == nil {
		return nil, nil
	}

	lease, err := l.kclient.CoordinationV1().Leases(l.namespace).Get(ctx, LeaseName(target), metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, err
	}

	// The record names the target it was claimed for: a handle without a
	// zone, as DeleteVolume gets for a shared volume, is resolved to it.
	// A parsed ID takes its zone label for the node, which may differ from
	// the Proxmox node name in case: keep the node the caller resolved for
	// the same zone. The Lease name leaves out the zone, so a caller for
	// another zone does not move the record's target. A zone-free ID names
	// no node: without one from the caller, take the copy's node, which is
	// the target's.
	if recorded, err := volume.NewVolumeFromVolumeID(lease.Annotations[TargetAnnotation]); err == nil {
		sameZone := recorded.Zone() == "" || recorded.Zone() == target.Zone()

		switch {
		case sameZone && target.Node() != "":
			recorded.SetNode(target.Node())
		case recorded.Node() == "":
			recorded.SetNode(lease.Annotations[NodeAnnotation])
		}

		target = recorded
	}

	rec := &record{
		target:    target,
		source:    lease.Annotations[SourceAnnotation],
		node:      lease.Annotations[NodeAnnotation],
		upid:      lease.Annotations[UPIDAnnotation],
		taskSaved: true,
		claimID:   lease.Annotations[ClaimAnnotation],
		discardID: lease.Annotations[DiscardAnnotation],
		lease:     lease,
	}

	if lease.Spec.AcquireTime != nil {
		rec.started = lease.Spec.AcquireTime.Time
	}

	if at, err := time.Parse(time.RFC3339, lease.Annotations[DiscardTimeAnnotation]); err == nil {
		rec.discardAt = at
	}

	return rec, nil
}

// claim creates the record of a copy that is about to start, without its
// task, and stores the created Lease in rec. Creating a Lease is atomic:
// it fails with an AlreadyExists error when another caller has claimed a
// copy into the same target.
func (l *leases) claim(ctx context.Context, rec *record) error {
	if l == nil {
		return nil
	}

	started := metav1.NewMicroTime(rec.started)
	rec.claimID = string(uuid.NewUUID())

	lease := &coordinationv1.Lease{
		Name:      LeaseName(rec.target),
		Namespace: l.namespace,
		Labels: map[string]string{
			Label: "true",
		},
		Annotations: map[string]string{
			NodeAnnotation:   rec.node,
			SourceAnnotation: rec.source,
			TargetAnnotation: rec.target.VolumeID(),
			ClaimAnnotation:  rec.claimID,
		},
		Spec: coordinationv1.LeaseSpec{
			AcquireTime: &started,
		},
	}

	created, err := l.kclient.CoordinationV1().Leases(l.namespace).Create(ctx, lease, metav1.CreateOptions{})
	if err != nil {
		return err
	}

	rec.lease = created

	return nil
}

// setTask adds rec's Proxmox task to the Lease claim stored. The update
// carries the claimed Lease's resource version, so it fails with a
// Conflict or NotFound error, rather than overwrite, when the claim has
// since been settled or replaced.
func (l *leases) setTask(ctx context.Context, rec *record) error {
	if l == nil || rec.lease == nil {
		return nil
	}

	lease := rec.lease.DeepCopy()
	lease.Annotations[UPIDAnnotation] = rec.upid

	updated, err := l.kclient.CoordinationV1().Leases(l.namespace).Update(ctx, lease, metav1.UpdateOptions{})
	if err != nil {
		return err
	}

	rec.lease = updated
	rec.taskSaved = true

	return nil
}

// reserve holds rec's target for the removal of what the failed copy rec
// left behind, until rec is settled. The reservation is an update of the
// Lease carrying the resource version just read, so of two callers only
// one gets it. While it holds, no later copy can claim the target, and
// neither settle nor Forget drops the record.
func (l *leases) reserve(ctx context.Context, rec *record) (reservation, error) {
	// Without records, a disk of the target's name may be a later copy's:
	// leave it, as before copies were recorded.
	if l == nil {
		return settled, nil
	}

	current, err := l.get(ctx, rec.target)
	if err != nil {
		return busy, err
	}

	// A record whose task was recorded since rec was read is a different
	// copy state: leave it to a caller that has read it.
	if current == nil || current.claimID != rec.claimID || current.upid != rec.savedUPID() {
		return settled, nil
	}

	if current.reservedByOther(rec.discardID) {
		return busy, nil
	}

	discardID := string(uuid.NewUUID())
	now := time.Now()

	lease := current.lease.DeepCopy()
	lease.Annotations[DiscardAnnotation] = discardID
	lease.Annotations[DiscardTimeAnnotation] = now.UTC().Format(time.RFC3339)

	updated, err := l.kclient.CoordinationV1().Leases(l.namespace).Update(ctx, lease, metav1.UpdateOptions{})
	if err != nil {
		if apierrors.IsConflict(err) {
			// Another caller changed the record first.
			return busy, nil
		}

		if apierrors.IsNotFound(err) {
			return settled, nil
		}

		return busy, err
	}

	rec.discardID = discardID
	rec.discardAt = now
	rec.lease = updated

	return reserved, nil
}

// settle drops rec, when the record for its target is still rec and no
// other caller holds it for removal: a later copy's claim, and a removal
// in progress, are left alone. A missing record, or one already replaced,
// is not an error.
func (l *leases) settle(ctx context.Context, rec *record) error {
	if l == nil {
		return nil
	}

	current, err := l.get(ctx, rec.target)
	if err != nil {
		return err
	}

	if current == nil || current.claimID != rec.claimID || current.upid != rec.savedUPID() || current.reservedByOther(rec.discardID) {
		return nil
	}

	// The preconditions make the delete fail, rather than drop a record
	// changed since it was read, where the API server enforces them.
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{}}
	if uid := current.uid(); uid != "" {
		opts.Preconditions.UID = &uid
	}

	if rv := current.lease.ResourceVersion; rv != "" {
		opts.Preconditions.ResourceVersion = &rv
	}

	err = l.kclient.CoordinationV1().Leases(l.namespace).Delete(ctx, LeaseName(rec.target), opts)
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}

	return nil
}
