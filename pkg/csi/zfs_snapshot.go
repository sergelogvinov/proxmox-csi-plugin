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
	"strconv"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	pxstorage "github.com/sergelogvinov/go-proxmox-rest/storage"
	csiconfig "github.com/sergelogvinov/proxmox-csi-plugin/pkg/config"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/zfs"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"

	"k8s.io/klog/v2"
)

// Native ZFS snapshots (features.zfs, VolumeSnapshotClass parameter snapshotMethod: zfs):
// snapshots are zfs snapshots, restores are zfs clones. A volume that still has snapshots
// is never deleted (Proxmox deletes with zfs destroy -r): it is marked retired and
// destroyed with its last snapshot, so snapshot IDs never move. See docs/zfs/design.md.

const storageTypeZFS = "zfspool"

type zfsFeature struct {
	client    zfs.Client
	storages  map[string]bool
	nodeHosts map[string]string
	locks     [64]sync.Mutex
}

func newZFSFeature(cfg *csiconfig.ZFSConfig) (*zfsFeature, error) {
	if cfg == nil {
		return nil, nil
	}

	if len(cfg.Storages) == 0 {
		return nil, errors.New("features.zfs.storages must list the storages that use native snapshots")
	}

	client, err := zfs.NewSSHClient(zfs.Config{
		User: cfg.SSHUser, Key: cfg.SSHKey, KeyFile: cfg.SSHKeyFile, Port: cfg.SSHPort,
		KnownHostsFile: cfg.KnownHostsFile, InsecureIgnoreHostKey: cfg.InsecureIgnoreHostKey,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create zfs ssh client: %w", err)
	}

	f := &zfsFeature{client: client, nodeHosts: cfg.NodeHosts, storages: map[string]bool{}}
	for _, s := range cfg.Storages {
		f.storages[s] = true
	}

	return f, nil
}

// zfsSnapshotOf splits a native snapshot ID's disk into the source disk and snapshot name.
func zfsSnapshotOf(vol *volume.Volume) (string, string, bool) {
	if vol == nil {
		return "", "", false
	}

	return strings.Cut(vol.Disk(), "@")
}

// zfsSnapshotSource returns the volume a native snapshot was taken of, else vol itself.
func zfsSnapshotSource(vol *volume.Volume) *volume.Volume {
	if disk, _, ok := zfsSnapshotOf(vol); ok {
		return volume.NewVolume(vol.Cluster(), vol.Node(), vol.Storage(), disk)
	}

	return vol
}

// zfsOwned reports whether vol is a volume of this controller on a native-snapshot storage.
// Replicas live under other VMIDs and are out of scope.
func (d *ControllerService) zfsOwned(vol *volume.Volume) bool {
	return d.zfs != nil && d.zfs.storages[vol.Storage()] && vol.VMID() == strconv.Itoa(d.vmID)
}

// zfsRestorePlacement places a native snapshot's restore: a clone lives on the snapshot's
// node, chosen whenever the requisite topology allows it, also when the request has none.
func (d *ControllerService) zfsRestorePlacement(request *csi.CreateVolumeRequest, replicate bool, region, zone string) (string, string, error) {
	id := request.GetVolumeContentSource().GetSnapshot().GetSnapshotId()
	if !strings.Contains(id, "@") {
		return region, zone, nil
	}

	if replicate {
		return "", "", status.Error(codes.InvalidArgument, "a native ZFS snapshot cannot be restored into a replicated volume")
	}

	src, err := volume.NewVolumeFromVolumeID(id)
	if err != nil {
		return "", "", status.Error(codes.InvalidArgument, err.Error())
	}

	if src.Node() != "" && topologyAllows(request.GetAccessibilityRequirements(), src.Region(), src.Node()) {
		return src.Region(), src.Node(), nil
	}

	return region, zone, nil
}

// topologyAllows reports whether the requisite topology admits region/zone (none admits all).
func topologyAllows(tr *csi.TopologyRequirement, region, zone string) bool {
	if len(tr.GetRequisite()) == 0 {
		return true
	}

	for _, top := range tr.GetRequisite() {
		if r, z := GetNodeTopology(top.GetSegments()); r == region && (z == "" || z == zone) {
			return true
		}
	}

	return false
}

// resolveZFSHost returns a node's SSH address: nodeHosts "<region>/<node>", then "<node>",
// else the node name. The cluster's API endpoint can be another node and is never used.
func (d *ControllerService) resolveZFSHost(cluster, node string) (string, error) {
	if node == "" {
		return "", status.Errorf(codes.Internal, "cannot resolve ZFS SSH host for cluster %q: unknown node", cluster)
	}

	for _, key := range []string{cluster + "/" + node, node} {
		if host := d.zfs.nodeHosts[key]; host != "" {
			return host, nil
		}
	}

	return node, nil
}

// zfsPool returns the pool of a zfspool storage, "" for other storage types.
func zfsPool(ctx context.Context, cl *proxmoxrest.Client, storage string) (string, error) {
	storages, err := cl.Storage().List(ctx, pxstorage.ListFilter{StorageID: storage})
	if err == nil && len(storages) == 0 {
		err = fmt.Errorf("proxmox storage config %s %w", storage, errStorageNotFound)
	}

	switch {
	case err != nil:
		return "", status.Error(codes.Internal, err.Error())
	case storages[0].Type != storageTypeZFS:
		return "", nil
	case storages[0].Pool == nil || *storages[0].Pool == "":
		return "", status.Errorf(codes.Internal, "proxmox zfspool storage %s has empty pool", storage)
	}

	return *storages[0].Pool, nil
}

// zfsTarget returns the SSH host and pool for an owned volume on a zfspool storage
// (ok false otherwise).
func (d *ControllerService) zfsTarget(ctx context.Context, cl *proxmoxrest.Client, vol *volume.Volume, node string) (string, string, bool, error) {
	if !d.zfsOwned(vol) {
		return "", "", false, nil
	}

	pool, err := zfsPool(ctx, cl, vol.Storage())
	if err != nil || pool == "" {
		return "", "", false, err
	}

	host, err := d.resolveZFSHost(vol.Cluster(), node)

	return host, pool, err == nil, err
}

// lockZFSVolume serializes, per volume, the snapshot check and creation with the volume's
// existence check and deletion. Volumes share a fixed set of locks.
func (d *ControllerService) lockZFSVolume(vol *volume.Volume) func() {
	if d.zfs == nil || !d.zfs.storages[vol.Storage()] {
		return func() {}
	}

	h := fnv.New32a()
	h.Write([]byte(vol.Cluster() + "/" + vol.Storage() + "/" + vol.Disk())) //nolint:errcheck,gosec

	m := &d.zfs.locks[h.Sum32()%uint32(len(d.zfs.locks))]
	m.Lock()

	return m.Unlock
}

func (d *ControllerService) createZFSSnapshot(
	ctx context.Context,
	cl *proxmoxrest.Client,
	storageConfig *pxstorage.Storage,
	vol *volume.Volume,
	name string,
	params map[string]string,
) (*csi.CreateSnapshotResponse, error) {
	if storageConfig.Type != storageTypeZFS || d.zfs == nil || !d.zfs.storages[vol.Storage()] {
		return nil, status.Errorf(codes.FailedPrecondition, "native ZFS snapshots of storage %s need it in features.zfs.storages", vol.Storage())
	}

	if !d.zfsOwned(vol) {
		return nil, status.Errorf(codes.InvalidArgument, "snapshotMethod=zfs does not support replicated volumes (%s)", vol.VolumeID())
	}

	if z := params["zone"]; z != "" && z != vol.Node() {
		return nil, status.Errorf(codes.InvalidArgument, "cross-zone snapshot (%s -> %s) is not supported with snapshotMethod=zfs", vol.Node(), z)
	}

	host, pool, _, err := d.zfsTarget(ctx, cl, vol, vol.Node())
	if err != nil {
		return nil, err
	}

	dataset := pool + "/" + vol.Disk()

	defer d.lockZFSVolume(vol)()

	// A retry returns the snapshot it already took, even if the volume is being deleted.
	exists, err := d.zfs.client.SnapshotExists(ctx, host, dataset, name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if !exists {
		if retired, err := d.zfs.client.IsRetired(ctx, host, dataset); err != nil || retired {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %s is being deleted (%v)", vol.VolumeID(), err)
		}

		if err := d.zfs.client.CreateSnapshot(ctx, host, dataset, name); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	size, created, err := d.zfs.client.SnapshotInfo(ctx, host, dataset, name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// The ID names the node holding the snapshot.
	snapshotID := vol.CopyVolume(fmt.Sprintf("%s@%s", vol.Disk(), name))
	snapshotID.SetZone(vol.Node())

	klog.V(3).InfoS("CreateSnapshot: native ZFS snapshot created", "cluster", vol.Cluster(), "snapshotID", snapshotID.VolumeID())

	return &csi.CreateSnapshotResponse{Snapshot: &csi.Snapshot{
		CreationTime:   timestamppb.New(created),
		SnapshotId:     snapshotID.VolumeID(),
		SourceVolumeId: vol.VolumeID(),
		SizeBytes:      size,
		ReadyToUse:     size > 0,
	}}, nil
}

func (d *ControllerService) cloneZFSSnapshot(
	ctx context.Context,
	cl *proxmoxrest.Client,
	storageConfig *pxstorage.Storage,
	srcVol *volume.Volume,
	srcDisk string,
	snapName string,
	destVol *volume.Volume,
) error {
	if destVol.Storage() != srcVol.Storage() || storageConfig.Type != storageTypeZFS {
		return status.Errorf(codes.InvalidArgument, "a native ZFS snapshot restores only into its own storage %s", srcVol.Storage())
	}

	if !d.zfsOwned(destVol) {
		return status.Errorf(codes.FailedPrecondition, "native ZFS snapshot restore on storage %s needs it in features.zfs.storages", destVol.Storage())
	}

	if destVol.Node() != srcVol.Node() {
		return status.Errorf(codes.InvalidArgument, "cannot clone ZFS snapshot across nodes (%s -> %s)", srcVol.Node(), destVol.Node())
	}

	host, pool, _, err := d.zfsTarget(ctx, cl, destVol, destVol.Node())
	if err != nil {
		return err
	}

	srcDataset := pool + "/" + srcDisk

	exists, err := d.zfs.client.SnapshotExists(ctx, host, srcDataset, snapName)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}

	if !exists {
		return status.Errorf(codes.NotFound, "snapshot %s is not found", srcVol.VolumeID())
	}

	if err := d.zfs.client.CloneSnapshot(ctx, host, srcDataset, snapName, pool+"/"+destVol.Disk()); err != nil {
		return status.Error(codes.Internal, err.Error())
	}

	return nil
}

func (d *ControllerService) deleteZFSSnapshot(
	ctx context.Context,
	cl *proxmoxrest.Client,
	vol *volume.Volume,
	disk string,
	snapName string,
) (*csi.DeleteSnapshotResponse, error) {
	src := zfsSnapshotSource(vol)
	if !d.zfsOwned(src) {
		return nil, status.Errorf(codes.FailedPrecondition, "native ZFS snapshot deletion on storage %s needs it in features.zfs.storages", vol.Storage())
	}

	host, pool, _, err := d.zfsTarget(ctx, cl, src, vol.Node())
	if err != nil {
		return nil, err
	}

	if err := d.zfs.client.DestroySnapshot(ctx, host, pool+"/"+disk, snapName); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	// The snapshot may have been the last thing keeping a retired volume. The cleanup's
	// own failures do not fail this deletion: any later cleanup finishes them.
	d.sweepZFSPool(ctx, host, pool)

	return &csi.DeleteSnapshotResponse{}, nil
}

// zfsRefuseRetired fails CreateVolume for an existing disk that is retired (a deleted
// volume kept for its snapshots, or one being deleted) or that disappeared meanwhile.
func (d *ControllerService) zfsRefuseRetired(ctx context.Context, cl *proxmoxrest.Client, vol *volume.Volume) error {
	host, pool, ok, err := d.zfsTarget(ctx, cl, vol, vol.Node())
	if err != nil || !ok {
		return err
	}

	retired, err := d.zfs.client.IsRetired(ctx, host, pool+"/"+vol.Disk())

	switch {
	case zfs.IsNotFound(err):
		return status.Errorf(codes.Unavailable, "volume %s disappeared, retry", vol.VolumeID())
	case err != nil:
		return status.Error(codes.Internal, err.Error())
	case retired:
		return status.Errorf(codes.Unavailable, "volume %s was deleted and is kept for its snapshots", vol.VolumeID())
	}

	return nil
}

// retireZFSVolume marks the volume retired before it is deleted, so no snapshot is taken
// of it and no CreateVolume reuses it if the Proxmox delete outlives the request. A
// volume with snapshots is kept (returns true): it goes with its last snapshot.
func (d *ControllerService) retireZFSVolume(ctx context.Context, cl *proxmoxrest.Client, node string, vol *volume.Volume) (bool, error) {
	host, pool, ok, err := d.zfsTarget(ctx, cl, vol, node)
	if err != nil || !ok {
		return false, err
	}

	dataset := pool + "/" + vol.Disk()

	has, err := d.zfs.client.HasSnapshots(ctx, host, dataset)
	if err == nil {
		err = d.zfs.client.Retire(ctx, host, dataset)
	}

	if err != nil {
		return false, status.Error(codes.Internal, err.Error())
	}

	if has {
		klog.V(3).InfoS("DeleteVolume: ZFS volume has snapshots, retired until they are deleted", "dataset", dataset)
	}

	return has, nil
}

// sweepRetiredZFS runs the cleanup after a volume's deletion.
func (d *ControllerService) sweepRetiredZFS(ctx context.Context, cl *proxmoxrest.Client, node string, vol *volume.Volume) {
	if host, pool, ok, err := d.zfsTarget(ctx, cl, vol, node); ok {
		d.sweepZFSPool(ctx, host, pool)
	} else if err != nil {
		klog.ErrorS(err, "ZFS cleanup skipped", "volumeID", vol.VolumeID())
	}
}

// sweepZFSPool destroys this controller's retired datasets that have no snapshots left.
// A destroyed clone can release its origin, which is retried at once. It keeps no state:
// any later cleanup finishes what a failed one left. Failures are logged.
func (d *ControllerService) sweepZFSPool(ctx context.Context, host, pool string) {
	retired, err := d.zfs.client.RetiredDatasets(ctx, host, pool)
	if err != nil {
		klog.ErrorS(err, "ZFS cleanup failed", "pool", pool)

		return
	}

	prefix := fmt.Sprintf("%s/vm-%d-", pool, d.vmID)
	pending := map[string]bool{}

	queue := retired[:0]
	for _, ds := range retired {
		if strings.HasPrefix(ds, prefix) {
			pending[ds] = true
			queue = append(queue, ds)
		}
	}

	for len(queue) > 0 {
		ds := queue[0]
		queue = queue[1:]

		gone, origin, err := d.zfs.client.DestroyRetired(ctx, host, ds)
		if err != nil {
			klog.ErrorS(err, "ZFS cleanup: cannot destroy retired dataset yet", "dataset", ds)

			continue
		}

		if gone {
			delete(pending, ds)
			klog.V(3).InfoS("ZFS retired dataset destroyed", "dataset", ds)

			if pending[origin] {
				queue = append(queue, origin)
			}
		}
	}
}
