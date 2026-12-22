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

package csi

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	pxcluster "github.com/sergelogvinov/go-proxmox-rest/cluster"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/qemu"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/tasks"
	"github.com/sergelogvinov/go-proxmox-rest/storage"
	toolsproxmox "github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/proxmox"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"

	"k8s.io/klog/v2"
)

const (
	// snapshotTypeParameter is the VolumeSnapshotClass parameter that selects the snapshot kind.
	snapshotTypeParameter = "snapshotType"
	snapshotTypeCopy      = "copy"
	snapshotTypeVM        = "vm"
)

// vmSnapshotIDRe matches the disk part of a snapshot ID made by a vm snapshot: the holder VM and the record on it.
var vmSnapshotIDRe = regexp.MustCompile(`^vm-(\d+)@(csi-[0-9a-f]{16})$`)

// snapshotKind takes, deletes and restores VolumeSnapshots of one kind. create gets the parameters of the
// VolumeSnapshotClass.
type snapshotKind interface {
	create(ctx context.Context, cl *proxmoxrest.Client, vol *volume.Volume, sc *storage.Storage, name string, params map[string]string) (*csi.Snapshot, error)
	delete(ctx context.Context, cl *proxmoxrest.Client, snap *volume.Volume) error
	restore(ctx context.Context, cl *proxmoxrest.Client, snap *volume.Volume, storageID, pv string) (*volume.Volume, error)
}

// snapshotKind returns the kind a VolumeSnapshotClass asks for, nil for the default copy.
func (d *ControllerService) snapshotKind(params map[string]string) (snapshotKind, error) {
	switch params[snapshotTypeParameter] {
	case "", snapshotTypeCopy:
		return nil, nil
	case snapshotTypeVM:
		return &vmSnapshots{vmID: d.vmID, locks: d.vmLocks}, nil
	}

	return nil, status.Errorf(codes.InvalidArgument, "%s %q is not supported, use %s or %s", snapshotTypeParameter, params[snapshotTypeParameter], snapshotTypeCopy, snapshotTypeVM)
}

// snapshotKindOfID returns the kind that made a snapshot ID, nil for the default copy, whose IDs have no "@".
func (d *ControllerService) snapshotKindOfID(snap *volume.Volume) snapshotKind {
	if snap != nil && strings.Contains(snap.Disk(), "@") {
		return &vmSnapshots{vmID: d.vmID, locks: d.vmLocks}
	}

	return nil
}

// vmSnapshots takes VolumeSnapshots as Proxmox VE snapshots of a holder VM. The holder is a stopped VM per node
// with no drive of its own. The volume is attached to it for the snapshot, so the snapshot is a record on the holder.
// A restore is a full clone of that record into a VM named after the new PersistentVolume, which owns the disk.
type vmSnapshots struct {
	vmID  int
	locks *VMLocks
}

// pluginVM is a VM the plugin made.
type pluginVM struct {
	id   int
	node string
}

// snapshotVMPrefix starts the name of every holder VM. The name has the node only, so a holder is found again
// whichever VM runs the controller.
const snapshotVMPrefix = "csi-snapshots-"

// SnapshotVMName is the name of the holder VM of a node.
func SnapshotVMName(node string) string {
	return snapshotVMPrefix + node
}

func isSnapshotVMName(name string) bool {
	return strings.HasPrefix(name, snapshotVMPrefix)
}

// recordName is the name of the record for a CSI snapshot name. Proxmox VE limits it to 40 characters.
func recordName(csiName string) string {
	h := fnv.New64a()
	fmt.Fprint(h, csiName)

	return fmt.Sprintf("csi-%016x", h.Sum64())
}

// proxmoxError answers a failed Proxmox VE call. A VM another task holds locked is Unavailable, a timeout or a
// cancel keeps its code, and anything else is Internal.
func proxmoxError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case strings.Contains(err.Error(), "can't lock file"), strings.Contains(err.Error(), "VM is locked ("):
		return status.Error(codes.Unavailable, err.Error())
	}

	return status.Error(codes.Internal, err.Error())
}

func (v *vmSnapshots) create(ctx context.Context, cl *proxmoxrest.Client, vol *volume.Volume, sc *storage.Storage, name string, params map[string]string) (snap *csi.Snapshot, err error) {
	if params["zone"] != "" {
		return nil, status.Error(codes.InvalidArgument, "parameter zone is not supported by vm snapshots")
	}

	// Only lvmthin is tested so far.
	if sc.Type != "lvmthin" {
		return nil, status.Errorf(codes.InvalidArgument, "storage type %s does not support vm snapshots, use lvmthin", sc.Type)
	}

	size, err := getVolumeSize(ctx, cl, vol)
	if err != nil {
		if err.Error() == ErrorNotFound {
			return nil, status.Errorf(codes.NotFound, "volume %s not found", vol.VolumeID())
		}

		return nil, status.Error(codes.Internal, err.Error())
	}

	holderName := SnapshotVMName(vol.Node())

	v.locks.Lock("snapshots/" + holderName)
	defer v.locks.Unlock("snapshots/" + holderName)

	holderID, err := ensureVM(ctx, cl, vol.Node(), holderName, v.vmID)
	if err != nil {
		return nil, proxmoxError(err)
	}

	holder, err := v.holder(ctx, cl, holderID, vol.Node())
	if err != nil {
		return nil, err
	}

	record := recordName(name)
	description := vol.VolID() + " " + name

	recs, err := cl.Nodes(holder.node).Qemu().Snapshot().List(ctx, holder.id)
	if err != nil {
		return nil, proxmoxError(err)
	}

	if i := slices.IndexFunc(recs, func(s qemu.Snapshot) bool { return s.Name == record }); i >= 0 {
		switch {
		case recs[i].Description != description:
			return nil, status.Errorf(codes.AlreadyExists, "snapshot name %s is used for another volume", name)
		case recs[i].SnapState != "":
			return nil, status.Errorf(codes.Unavailable, "record %s of VM %d is in state %s", record, holder.id, recs[i].SnapState)
		}

		// A retry may follow a call whose detach failed, which left a drive that breaks the next record.
		if err := dropOwnDrives(ctx, cl, holder, vol); err != nil {
			return nil, proxmoxError(err)
		}

		return answer(vol, holder, record, size, recs[i].SnapTime), nil
	}

	if err := dropOwnDrives(ctx, cl, holder, vol); err != nil {
		return nil, proxmoxError(err)
	}

	if err := checkHolderFree(ctx, cl, holder, vol); err != nil {
		return nil, err
	}

	if _, err := attachVolume(ctx, cl, holder.id, vol, map[string]string{"backup": "0"}); err != nil {
		return nil, proxmoxError(err)
	}

	// Unlinking a drive of a disk the holder does not own frees nothing. A drive left behind fails the call, so the
	// retry unlinks it and finds the record.
	defer func() {
		if derr := detachVolume(context.WithoutCancel(ctx), cl, holder.id, vol); derr != nil {
			klog.ErrorS(derr, "CreateSnapshot: failed to detach the volume from the holder VM", "vmID", holder.id, "volumeID", vol.VolumeID())

			if err == nil {
				snap, err = nil, status.Errorf(codes.Unavailable, "failed to detach volume %s from VM %d: %v", vol.VolumeID(), holder.id, derr)
			}
		}
	}()

	// The snapshot is crash-consistent: the guest is not asked to flush.
	task, err := cl.Nodes(holder.node).Qemu().Snapshot().Create(ctx, holder.id, &qemu.CreateSnapshotOptions{Snapname: record, Description: description})
	if err != nil {
		return nil, proxmoxError(err)
	}

	if err := task.Wait(ctx, &tasks.WaitOptions{Timeout: time.Minute}); err != nil {
		return nil, proxmoxError(err)
	}

	recs, err = cl.Nodes(holder.node).Qemu().Snapshot().List(ctx, holder.id)
	if err != nil {
		return nil, proxmoxError(err)
	}

	var created int64

	for _, s := range recs {
		if s.Name == record {
			created = s.SnapTime
		}
	}

	return answer(vol, holder, record, size, created), nil
}

// holder returns the holder VM id, which must be on the volume's node.
func (v *vmSnapshots) holder(ctx context.Context, cl *proxmoxrest.Client, id int, node string) (*pluginVM, error) {
	holderNode, err := findVMNode(ctx, cl, id)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if holderNode != node {
		return nil, status.Errorf(codes.Internal, "VM %d is on %s. Migrate it back to %s", id, holderNode, node)
	}

	return &pluginVM{id: id, node: node}, nil
}

func answer(vol *volume.Volume, holder *pluginVM, record string, size, created int64) *csi.Snapshot {
	id := volume.NewVolume(vol.Region(), vol.Node(), vol.Storage(), fmt.Sprintf("vm-%d@%s", holder.id, record))

	klog.V(3).InfoS("CreateSnapshot: snapshot ready", "volumeID", vol.VolumeID(), "snapshotID", id.VolumeID())

	return &csi.Snapshot{
		CreationTime:   timestamppb.New(time.Unix(created, 0)),
		SnapshotId:     id.VolumeID(),
		SourceVolumeId: vol.VolumeID(),
		SizeBytes:      size,
		ReadyToUse:     true,
	}
}

// ParseVMSnapshot splits a snapshot ID into the holder VM and the record on it.
func ParseVMSnapshot(snap *volume.Volume) (int, string, error) {
	m := vmSnapshotIDRe.FindStringSubmatch(snap.Disk())
	if m == nil {
		return 0, "", fmt.Errorf("snapshot %s is not a vm snapshot ID", snap.VolumeID())
	}

	id, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, "", fmt.Errorf("snapshot %s has no VM ID: %w", snap.VolumeID(), err)
	}

	return id, m[2], nil
}

func (v *vmSnapshots) delete(ctx context.Context, cl *proxmoxrest.Client, snap *volume.Volume) error {
	id, record, err := ParseVMSnapshot(snap)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	node, err := findVMNode(ctx, cl, id)
	if err != nil {
		if errors.Is(err, errVirtualMachineNotFound) {
			return nil
		}

		return status.Error(codes.Internal, err.Error())
	}

	name := SnapshotVMName(snap.Node())

	v.locks.Lock("snapshots/" + name)
	defer v.locks.Unlock("snapshots/" + name)

	recs, err := cl.Nodes(node).Qemu().Snapshot().List(ctx, id)
	if err != nil {
		return proxmoxError(err)
	}

	if !slices.ContainsFunc(recs, func(s qemu.Snapshot) bool { return s.Name == record }) {
		return nil
	}

	// Proxmox VE leaves the record's volume as an unused entry of the holder once the record is gone.
	file := ""

	if rec, err := cl.Nodes(node).Qemu().Snapshot().GetConfig(ctx, id, record); err == nil {
		file, _ = soleDrive(rec)
	}

	// Force drops the record also when the storage lost its snapshot.
	task, err := cl.Nodes(node).Qemu().Snapshot().Delete(ctx, id, record, true)
	if err != nil {
		return proxmoxError(err)
	}

	if err := task.Wait(ctx, &tasks.WaitOptions{Timeout: time.Minute}); err != nil {
		return proxmoxError(err)
	}

	if file == "" {
		return nil
	}

	// Only the entry of this record's volume, and only a volume the holder does not own, since Proxmox VE frees an
	// owned one with its entry.
	if strings.Contains(file, fmt.Sprintf(":vm-%d-", id)) {
		return nil
	}

	if err := unlinkEntries(ctx, cl, &pluginVM{id: id, node: node}, func(c *qemu.Config) []string {
		var ids []string

		for n, f := range c.Unused {
			if f == file {
				ids = append(ids, "unused"+strconv.Itoa(n))
			}
		}

		return ids
	}); err != nil {
		return proxmoxError(err)
	}

	return nil
}

// dropOwnDrives unlinks the drives of vol on the holder. An earlier call for the same volume that failed may have
// left one, and two drives make a record that cannot be restored. Drives of other volumes are never touched, since
// another cluster may use the same holder.
func dropOwnDrives(ctx context.Context, cl *proxmoxrest.Client, holder *pluginVM, vol *volume.Volume) error {
	return unlinkEntries(ctx, cl, holder, func(c *qemu.Config) []string {
		var ids []string

		for lun, d := range c.SCSI {
			if d.File == vol.VolID() {
				ids = append(ids, deviceNamePrefix+strconv.Itoa(lun))
			}
		}

		return ids
	})
}

// checkHolderFree is Unavailable while the holder has a drive of another volume, which another cluster is
// snapshotting. The config is read fresh, so the CO retries once that drive is gone.
func checkHolderFree(ctx context.Context, cl *proxmoxrest.Client, holder *pluginVM, vol *volume.Volume) error {
	cfg, err := toolsproxmox.GetVMCurrentConfig(ctx, cl, holder.node, holder.id)
	if err != nil {
		return proxmoxError(err)
	}

	for _, d := range cfg.SCSI {
		if d.File != vol.VolID() && !strings.Contains(d.File, fmt.Sprintf(":vm-%d-", holder.id)) {
			return status.Errorf(codes.Unavailable, "VM %d is busy with another volume", holder.id)
		}
	}

	return nil
}

// unlinkEntries unlinks the entries of the holder's config that pick returns.
func unlinkEntries(ctx context.Context, cl *proxmoxrest.Client, holder *pluginVM, pick func(*qemu.Config) []string) error {
	cfg, err := toolsproxmox.GetVMCurrentConfig(ctx, cl, holder.node, holder.id)
	if err != nil {
		return err
	}

	ids := pick(cfg)
	if len(ids) == 0 {
		return nil
	}

	return cl.Nodes(holder.node).Qemu().Unlink(ctx, holder.id, &qemu.UnlinkOptions{IDList: ids})
}

func (v *vmSnapshots) restore(ctx context.Context, cl *proxmoxrest.Client, snap *volume.Volume, storageID, pv string) (*volume.Volume, error) {
	if snap.Storage() != storageID {
		return nil, status.Errorf(codes.InvalidArgument, "storage mismatch: requested storage %s does not match snapshot storage %s", storageID, snap.Storage())
	}

	id, record, err := ParseVMSnapshot(snap)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	rec, err := cl.Nodes(snap.Node()).Qemu().Snapshot().GetConfig(ctx, id, record)
	if err != nil {
		return nil, proxmoxError(err)
	}

	file, ok := soleDrive(rec)
	if !ok {
		return nil, status.Errorf(codes.Internal, "record %s does not hold one volume", record)
	}

	// The description names the volume the record was made for. A mix-up must fail here, not restore other data.
	if !strings.HasPrefix(rec.Description, file+" ") {
		return nil, status.Errorf(codes.FailedPrecondition, "record %s holds %s, which is not the volume it was made for", record, file)
	}

	// The storage deletes a volume's snapshots with the volume, also when it is deleted outside the plugin.
	diskStorage, disk, _ := strings.Cut(file, ":")

	if _, err := getVolumeSize(ctx, cl, volume.NewVolume(snap.Region(), snap.Node(), diskStorage, disk)); err != nil {
		if err.Error() == ErrorNotFound {
			return nil, status.Errorf(codes.NotFound, "snapshot %s is lost: its volume %s was deleted, and the storage deleted its snapshots with it", snap.VolumeID(), file)
		}

		return nil, status.Errorf(codes.Internal, "failed to get the size of %s: %v", file, err)
	}

	// The restores take one ID at a time, since a clone lists its VM only once its task runs.
	v.locks.Lock("snapshots/restore")
	defer v.locks.Unlock("snapshots/restore")

	vm, busy, err := findRestoreVM(ctx, cl, pv, snap.Node())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	switch {
	case vm == nil && busy != 0:
		return nil, status.Errorf(codes.Unavailable, "VM %d on %s is being created. The restore waits for it", busy, snap.Node())
	case vm == nil:
		if vm, err = v.clone(ctx, cl, snap, id, record, pv); err != nil {
			return nil, err
		}
	}

	return restoredVolume(ctx, cl, snap, vm)
}

// findRestoreVM returns the VM named name. Proxmox VE lists a stopped VM without a name as "VM <vmid>", and a clone
// gets its name only once its copy is done, so such a VM on node that a clone still locks is returned as busy.
func findRestoreVM(ctx context.Context, cl *proxmoxrest.Client, name, node string) (vm *pluginVM, busy int, err error) {
	resources, err := cl.Cluster().Resources().List(ctx, pxcluster.ListFilter{Type: pxcluster.ResourceTypeVM, GuestType: guestTypeQemu})
	if err != nil {
		return nil, 0, err
	}

	for _, rs := range resources {
		nameless := (rs.Name == "" || rs.Name == fmt.Sprintf("VM %d", rs.VMID)) && rs.Node == node && rs.Status == string(qemu.VMStatusStopped)
		if rs.Name != name && !nameless {
			continue
		}

		cfg, err := toolsproxmox.GetVMCurrentConfig(ctx, cl, rs.Node, rs.VMID)
		if err != nil {
			return nil, 0, err
		}

		switch {
		case cfg.Name == name:
			return &pluginVM{id: rs.VMID, node: rs.Node}, 0, nil
		case cfg.Name == "" && cfg.Lock == "clone":
			busy = rs.VMID
		}
	}

	return nil, busy, nil
}

// clone makes the restore VM from the record with a full clone, and waits for the copy.
func (v *vmSnapshots) clone(ctx context.Context, cl *proxmoxrest.Client, snap *volume.Volume, id int, record, pv string) (*pluginVM, error) {
	resources, err := cl.Cluster().Resources().List(ctx, pxcluster.ListFilter{Type: pxcluster.ResourceTypeVM})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	newID, err := freeVMID(ctx, cl, resources, v.vmID)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	task, err := cl.Nodes(snap.Node()).Qemu().Clone(ctx, id, &qemu.CloneOptions{
		NewID:       newID,
		Name:        pv,
		Description: fmt.Sprintf("Disk of Kubernetes PersistentVolume %s, restored from VolumeSnapshot %s. Delete the PersistentVolume, not this VM.", pv, snap.VolumeID()),
		Snapname:    record,
		Full:        new(true),
	})
	if err != nil {
		return nil, proxmoxError(err)
	}

	// A retry after the wait finds the copy by its clone lock and waits for it.
	if err := task.Wait(ctx, &tasks.WaitOptions{Timeout: 5 * time.Minute}); err != nil {
		return nil, proxmoxError(err)
	}

	return &pluginVM{id: newID, node: snap.Node()}, nil
}

// restoredVolume returns the disk of a finished restore VM.
func restoredVolume(ctx context.Context, cl *proxmoxrest.Client, snap *volume.Volume, vm *pluginVM) (*volume.Volume, error) {
	cfg, err := toolsproxmox.GetVMCurrentConfig(ctx, cl, vm.node, vm.id)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if cfg.Lock != "" {
		return nil, status.Errorf(codes.Unavailable, "VM %d is still %s", vm.id, cfg.Lock)
	}

	if vm.node != snap.Node() {
		return nil, status.Errorf(codes.Internal, "VM %d is on %s. Migrate it back to %s", vm.id, vm.node, snap.Node())
	}

	file, _ := soleDrive(cfg)
	diskStorage, disk, _ := strings.Cut(file, ":")
	vol := volume.NewVolume(snap.Region(), vm.node, diskStorage, disk)

	// A clone owns its disk, which another VM of that name does not.
	if file == "" || vol.VMID() != strconv.Itoa(vm.id) {
		return nil, status.Errorf(codes.Internal, "VM %d does not hold one SCSI drive of its own", vm.id)
	}

	vol.SetRestored(cfg.Name)

	return vol, nil
}

// soleDrive returns the file of the only SCSI drive of cfg.
func soleDrive(cfg *qemu.Config) (string, bool) {
	if len(cfg.SCSI) != 1 {
		return "", false
	}

	for _, d := range cfg.SCSI {
		return d.File, true
	}

	return "", false
}

// HasVMSnapshots reports whether the holder VM of vol's node has a record of vol. The storage deletes a volume's
// snapshots with the volume, so a volume with records is not deleted.
func HasVMSnapshots(ctx context.Context, cl *proxmoxrest.Client, vol *volume.Volume) (bool, error) {
	resources, err := cl.Cluster().Resources().List(ctx, pxcluster.ListFilter{Type: pxcluster.ResourceTypeVM, GuestType: guestTypeQemu})
	if err != nil {
		return false, err
	}

	for _, rs := range resources {
		if rs.Name != SnapshotVMName(vol.Node()) {
			continue
		}

		recs, err := cl.Nodes(rs.Node).Qemu().Snapshot().List(ctx, rs.VMID)
		if err != nil {
			return false, err
		}

		return slices.ContainsFunc(recs, func(r qemu.Snapshot) bool { return strings.HasPrefix(r.Description, vol.VolID()+" ") }), nil
	}

	return false, nil
}

// deleteRestoredVolume destroys the restore VM of a restored volume, which frees the disk. A VM that took the ID of
// a deleted restore VM has another name and is left alone.
func deleteRestoredVolume(ctx context.Context, cl *proxmoxrest.Client, vol *volume.Volume) error {
	id, err := strconv.Atoi(vol.VMID())
	if err != nil {
		return nil //nolint:nilerr // a disk of no VM has no restore VM
	}

	node, err := findVMNode(ctx, cl, id)
	if err != nil {
		if errors.Is(err, errVirtualMachineNotFound) {
			return nil
		}

		return status.Error(codes.Internal, err.Error())
	}

	cfg, err := toolsproxmox.GetVMCurrentConfig(ctx, cl, node, id)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}

	if cfg.Name != vol.RestoredPV() {
		return nil
	}

	if err := deleteVM(ctx, cl, node, id); err != nil {
		return status.Error(codes.Internal, err.Error())
	}

	return nil
}
