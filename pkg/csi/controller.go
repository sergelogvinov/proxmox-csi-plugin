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
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-lib-utils/protosanitizer"
	"github.com/patrickmn/go-cache"
	"github.com/siderolabs/go-retry/retry"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pxpool "github.com/sergelogvinov/go-proxmox-pool"
	proxmoxrest "github.com/sergelogvinov/go-proxmox-rest"
	pxstorage "github.com/sergelogvinov/go-proxmox-rest/storage"
	csiconfig "github.com/sergelogvinov/proxmox-csi-plugin/pkg/config"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/metrics"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/kubernetes/copytask"
	toolsproxmox "github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/proxmox"
	utilsnode "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/node"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	deviceNamePrefix = "scsi"

	// resizeRequired is the key for the volume context parameter to indicate whether resize is required after restore from snapshot
	resizeRequired = "resizeRequired"

	// nodeCacheTTL is how long the Proxmox node list, which zone labels are
	// resolved against, is cached.
	nodeCacheTTL = 30 * time.Second
)

var controllerCaps = []csi.ControllerServiceCapability_RPC_Type{
	csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
	csi.ControllerServiceCapability_RPC_GET_CAPACITY,
	csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
	csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
	csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
	csi.ControllerServiceCapability_RPC_GET_VOLUME,
	csi.ControllerServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
	csi.ControllerServiceCapability_RPC_MODIFY_VOLUME,
}

// ControllerService is the controller service for the CSI driver
type ControllerService struct {
	csi.UnimplementedControllerServer

	pxpool   *pxpool.ProxmoxPool
	kclient  kubernetes.Interface
	Provider csiconfig.Provider
	vmID     int

	storageCapacity *cache.Cache
	vmLocks         *VMLocks
	copyTasks       *copytask.Tracker
}

// NewControllerService returns a new controller service
func NewControllerService(kclient kubernetes.Interface, cloudConfig string) (*ControllerService, error) {
	cfg, err := csiconfig.ReadCloudConfigFromFile(cloudConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to read config: %v", err)
	}

	px, err := pxpool.NewProxmoxPool(cfg.Clusters,
		pxpool.WithCacheTTL(pxpool.ResourceKindNode, nodeCacheTTL),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create proxmox cluster client: %v", err)
	}

	d := &ControllerService{
		pxpool:   px,
		kclient:  kclient,
		Provider: cfg.Features.Provider,
		vmID:     cfg.Features.ControllerVMID,
	}

	d.Init()

	namespace := copytask.Namespace()

	d.copyTasks = copytask.New(kclient, namespace)
	if !d.copyTasks.Recording() {
		klog.InfoS("Controller namespace is unknown, disk copies are not tracked: set the NAMESPACE environment variable")
	} else {
		klog.V(2).InfoS("Tracking disk copies in Leases", "namespace", namespace)
	}

	return d, nil
}

// ProxmoxPool returns the controller's Proxmox client pool. Intended for tests
// that need to point a region's client at an in-memory fake server after the
// service has already been constructed from static configuration.
func (d *ControllerService) ProxmoxPool() *pxpool.ProxmoxPool {
	return d.pxpool
}

// Init initializes the controller service
func (d *ControllerService) Init() {
	if d.vmLocks == nil {
		d.vmLocks = NewVMLocks()
	}

	if d.storageCapacity == nil {
		d.storageCapacity = cache.New(time.Minute, 5*time.Minute)
	}
}

// CreateVolume creates a volume
//
//nolint:gocyclo,cyclop
func (d *ControllerService) CreateVolume(ctx context.Context, request *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	klog.V(4).InfoS("CreateVolume: called", "args", protosanitizer.StripSecrets(request))

	pvc := request.GetName()
	if len(pvc) == 0 {
		return nil, status.Error(codes.InvalidArgument, "VolumeName must be provided")
	}

	volCapabilities := request.GetVolumeCapabilities()
	if volCapabilities == nil {
		return nil, status.Error(codes.InvalidArgument, "VolumeCapabilities must be provided")
	}

	params, err := ExtractParameters(request.GetParameters())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	paramsVAC, err := ExtractModifyVolumeParameters(request.GetMutableParameters())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	klog.V(5).InfoS("CreateVolume: parameters", "parameters", params, "modifyParameters", paramsVAC)

	if params.StorageID == "" {
		return nil, status.Error(codes.InvalidArgument, "parameter storage must be provided")
	}

	volSizeBytes := DefaultVolumeSizeBytes
	if request.GetCapacityRange() != nil {
		volSizeBytes = RoundUpSizeBytes(request.GetCapacityRange().GetRequiredBytes(), MinChunkSizeBytes)
	}

	accessibleTopology := request.GetAccessibilityRequirements()

	region, zone := locationFromTopologyRequirement(accessibleTopology)
	if region == "" {
		err := status.Error(codes.Internal, "cannot find best region")
		klog.ErrorS(err, "CreateVolume: region is empty", "accessibleTopology", accessibleTopology)

		return nil, err
	}

	var srcVol *volume.Volume

	contentSource := request.GetVolumeContentSource()
	if contentSource != nil {
		if contentSource.GetVolume() != nil {
			srcVol, err = volume.NewVolumeFromVolumeID(contentSource.GetVolume().GetVolumeId())
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
		}

		if contentSource.GetSnapshot() != nil {
			srcVol, err = volume.NewVolumeFromVolumeID(contentSource.GetSnapshot().GetSnapshotId())
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
		}
	}

	if srcVol != nil {
		if srcVol.Region() != region {
			err := status.Error(codes.InvalidArgument, "source snapshot region does not match the requested region")
			klog.ErrorS(err, "CreateVolume: source snapshot region does not match the requested region", "sourceRegion", srcVol.Region(), "requestedRegion", region)

			return nil, err
		}

		if _, err = d.checkVolume(ctx, srcVol); err != nil {
			if status.Code(err) == codes.NotFound {
				klog.ErrorS(err, "CreateVolume: zone or volume not found", "contentSourceID", srcVol.VolumeID())

				return nil, err
			}

			klog.ErrorS(err, "CreateVolume: failed to check volume", "cluster", srcVol.Cluster(), "contentSourceID", srcVol.VolumeID())

			return nil, err
		}
	}

	cl, err := d.pxpool.Get(region)
	if err != nil {
		klog.ErrorS(err, "CreateVolume: failed to get proxmox cluster", "cluster", region)

		return nil, status.Error(codes.Internal, err.Error())
	}

	storages, err := cl.Storage().List(ctx, pxstorage.ListFilter{StorageID: params.StorageID})
	if err != nil {
		klog.ErrorS(err, "CreateVolume: failed to get proxmox storage config", "cluster", region, "storage", params.StorageID)

		return nil, status.Errorf(codes.Internal, "failed to get proxmox storage config: %v", err)
	}

	if len(storages) == 0 {
		return nil, status.Errorf(codes.NotFound, "proxmox storage config %s %v", params.StorageID, errStorageNotFound)
	}

	storageConfig := &storages[0]

	klog.V(5).InfoS("CreateVolume: storage config", "storage", storageConfig)

	// Proxmox cannot copy a volume within the same shared storage: its storage copy
	// returns without copying anything when the source and the target are the same
	// shared storage (PVE::Storage::storage_migrate).
	if srcVol != nil && storageConfig.Shared && srcVol.Storage() == params.StorageID {
		err := status.Errorf(codes.InvalidArgument, "creating a volume from %s is not supported: Proxmox cannot copy volumes within shared storage %s", srcVol.VolumeID(), params.StorageID)
		klog.ErrorS(err, "CreateVolume: unsupported volume source", "cluster", region, "contentSourceID", srcVol.VolumeID())

		return nil, err
	}

	if zone == "" {
		if !storageConfig.Shared {
			return nil, status.Error(codes.InvalidArgument, "zone must be provided")
		}

		zones, err := storageNodes(ctx, cl, params.StorageID)
		if err != nil {
			klog.ErrorS(err, "CreateVolume: failed to get zones with storage", "cluster", region, "storage", params.StorageID)

			return nil, status.Errorf(codes.Internal, "failed to get zones with storage %s: %v", params.StorageID, err)
		}

		if len(zones) == 0 {
			err := fmt.Errorf("failed to find best zone: no nodes with the storage %s", params.StorageID)
			klog.ErrorS(err, "CreateVolume: failed to find best zone: no nodes with the storage", "cluster", region, "storage", params.StorageID)

			return nil, status.Error(codes.Internal, err.Error())
		}

		zone = zones[0]
	}

	// The zone label may differ from the Proxmox node name in case only:
	// the label stays in the topology and the volume ID, API calls use the
	// node name.
	zoneNode, err := resolveNode(ctx, d.pxpool, region, zone, "zone")
	if err != nil {
		klog.ErrorS(err, "CreateVolume: failed to resolve zone", "cluster", region, "zone", zone)

		return nil, err
	}

	topology := []*csi.Topology{
		{
			Segments: map[string]string{
				corev1.LabelTopologyRegion: region,
				corev1.LabelTopologyZone:   zone,
			},
		},
	}

	if storageConfig.Shared {
		switch storageConfig.Type {
		case "cifs", "pbs": // nolint: goconst
			return nil, status.Error(codes.Internal, "error: shared storage type cifs, pbs are not supported")
		}

		topology = []*csi.Topology{}

		for _, node := range storageConfig.Nodes {
			if node == "" {
				continue
			}

			// The requested zone's node keeps the label's spelling, so the
			// PV's topology matches the node label the request came from.
			zoneLabel := node
			if node == zoneNode {
				zoneLabel = zone
			}

			topology = append(topology, &csi.Topology{
				Segments: map[string]string{
					corev1.LabelTopologyRegion: region,
					corev1.LabelTopologyZone:   zoneLabel,
				},
			})
		}

		if len(topology) == 0 {
			topology = append(topology, &csi.Topology{
				Segments: map[string]string{
					corev1.LabelTopologyRegion: region,
				},
			})
		}
	}

	id := d.vmID

	var replicateNodes []string

	if params.Replicate {
		if storageConfig.Type != "zfspool" {
			return nil, status.Error(codes.Internal, "error: storage type is not zfs in replication mode")
		}

		if params.ReplicateZones == "" {
			return nil, status.Error(codes.InvalidArgument, "parameter replicateZones must be provided in replication mode")
		}

		for z := range strings.SplitSeq(params.ReplicateZones, ",") {
			z = strings.TrimSpace(z)

			node, err := resolveNode(ctx, d.pxpool, region, z, "replicate zone")
			if err != nil {
				klog.ErrorS(err, "CreateVolume: failed to resolve replicate zone", "cluster", region, "zone", z)

				return nil, err
			}

			replicateNodes = append(replicateNodes, node)
		}

		id, err = prepareReplication(ctx, cl, zoneNode, pvc, d.vmID)
		if err != nil {
			klog.ErrorS(err, "CreateVolume: failed to prepare replication", "cluster", region, "zone", zone)

			return nil, status.Error(codes.Internal, err.Error())
		}

		topology = []*csi.Topology{}

		for z := range strings.SplitSeq(params.ReplicateZones, ",") {
			topology = append(topology, &csi.Topology{
				Segments: map[string]string{
					corev1.LabelTopologyRegion: region,
					corev1.LabelTopologyZone:   strings.TrimSpace(z),
				},
			})
		}
	}

	format := ""

	switch storageConfig.Type {
	case "lvm":
		// LVM Snapshots as Volume-Chain are a technology preview.
		if storageConfig.SnapshotAsVolumeChain != nil && *storageConfig.SnapshotAsVolumeChain {
			format = "raw"
		}

		if params.StorageFormat == "qcow2" {
			format = params.StorageFormat
		}
	case "dir", "nfs", "cifs", "cephfs", "btrfs": // nolint: goconst
		format = "raw"
		if params.StorageFormat == "qcow2" {
			format = params.StorageFormat
		}
	}

	vol := volume.NewVolume(region, zone, params.StorageID, fmt.Sprintf("vm-%d-%s", id, pvc), format)
	vol.SetNode(zoneNode)

	klog.V(5).InfoS("CreateVolume: creating volume", "cluster", region, "zone", zone, "volumeID", vol.VolumeID(), "size", volSizeBytes)

	// Proxmox lists a copy's target before the copy has written it: a retry
	// must not take a listed target for a finished copy.
	if srcVol != nil {
		if err = copyGRPCError(d.copyTasks.Check(ctx, cl, vol)); err != nil {
			klog.V(3).InfoS("CreateVolume: volume copy is not finished", "cluster", region, "volumeID", vol.VolumeID(), "contentSourceID", srcVol.VolumeID(), "reason", err)

			return nil, err
		}
	}

	size, err := getVolumeSize(ctx, cl, vol)
	if err == nil && srcVol != nil {
		// The target is listed: check again for a copy claimed since the
		// first check, so the readiness decision covers the target read.
		if err = copyGRPCError(d.copyTasks.Check(ctx, cl, vol)); err != nil {
			klog.V(3).InfoS("CreateVolume: volume copy is not finished", "cluster", region, "volumeID", vol.VolumeID(), "contentSourceID", srcVol.VolumeID(), "reason", err)

			return nil, err
		}

		// A failed copy may have been removed since the read: read again,
		// and copy again if the target is gone.
		size, err = getVolumeSize(ctx, cl, vol)
	}

	if err != nil {
		if err.Error() != ErrorNotFound {
			klog.ErrorS(err, "CreateVolume: failed to check volume", "cluster", region, "volumeID", vol.VolumeID())

			return nil, status.Errorf(codes.Internal, "failed to check volume: %v", err)
		}

		mc := metrics.NewMetricContext("createVolume")

		if srcVol != nil {
			size, err := getVolumeSize(ctx, cl, srcVol)
			if err != nil {
				if err.Error() != ErrorNotFound {
					klog.ErrorS(err, "CreateVolume: failed to check volume", "cluster", region, "volumeID", srcVol.VolumeID())

					return nil, status.Error(codes.Internal, err.Error())
				}

				return nil, status.Errorf(codes.NotFound, "snapshot %s is not found", srcVol.VolumeID())
			}

			if size == 0 {
				return nil, status.Errorf(codes.Unavailable, "snapshot %s is not yet available", srcVol.VolumeID())
			}

			klog.V(5).InfoS("CreateVolume: creating volume from snapshot", "volumeID", vol.VolumeID(), "snapshotID", srcVol.VolumeID())

			if vol.Storage() != srcVol.Storage() {
				return nil, status.Errorf(codes.InvalidArgument, "storage mismatch: requested storage %s does not match snapshot storage %s", vol.Storage(), srcVol.Storage())
			}

			if err = copyGRPCError(d.copyTasks.Copy(ctx, cl, srcVol, vol)); mc.ObserveRequest(err) != nil {
				return nil, err
			}
		} else {
			if err = createVolume(ctx, cl, vol, volSizeBytes); mc.ObserveRequest(err) != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		}

		err := retry.Constant(TaskTimeout*time.Second, retry.WithUnits(TaskStatusCheckInterval*time.Second)).RetryWithContext(ctx, func(ctx context.Context) error {
			size, err = getVolumeSize(ctx, cl, vol)
			if err != nil {
				if err.Error() == ErrorNotFound {
					klog.V(5).InfoS("CreateVolume: failed to get volume size, retrying", "cluster", region, "volumeID", vol.VolumeID())

					return retry.ExpectedError(err)
				}

				return fmt.Errorf("failed to get volume size: %v", err)
			}

			return nil
		})
		if err != nil {
			klog.ErrorS(err, "CreateVolume: failed to get volume size after creation", "cluster", region, "volumeID", vol.VolumeID())

			return nil, status.Errorf(codes.Internal, "failed to get volume size after creation: %s %s %v", vol.VolumeID(), vol.VolID(), err)
		}
	}

	if size < volSizeBytes {
		if srcVol != nil {
			if size == 0 {
				return nil, status.Errorf(codes.Unavailable, "volume %s is not yet available", srcVol.VolumeID())
			}

			params.ResizeRequired = new(true)
			params.ResizeSizeBytes = volSizeBytes
		}

		if srcVol == nil {
			klog.InfoS("CreateVolume: volume has been created with different capacity", "cluster", region, "volumeID", vol.VolumeID(), "size", size, "requestedSize", volSizeBytes)
		}
	}

	volumeID := vol.VolumeID()

	if params.Replicate {
		err = createReplication(ctx, cl, id, vol, replicateNodes, params)
		if err != nil {
			klog.ErrorS(err, "CreateVolume: failed to create replication", "cluster", region, "volumeID", vol.VolumeID(), "vmID", id)

			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	if storageConfig.Shared || params.Replicate {
		volumeID = vol.VolumeSharedID()
	}

	klog.V(3).InfoS("CreateVolume: volume created", "cluster", vol.Cluster(), "volumeID", volumeID, "size", volSizeBytes)

	volume := csi.Volume{
		VolumeId:           volumeID,
		VolumeContext:      paramsVAC.MergeMap(params.ToMap()),
		ContentSource:      contentSource,
		CapacityBytes:      volSizeBytes,
		AccessibleTopology: topology,
	}

	return &csi.CreateVolumeResponse{Volume: &volume}, nil
}

// DeleteVolume deletes a volume.
func (d *ControllerService) DeleteVolume(ctx context.Context, request *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	klog.V(4).InfoS("DeleteVolume: called", "args", protosanitizer.StripSecrets(request))

	vol, err := volume.NewVolumeFromVolumeID(request.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		klog.ErrorS(err, "DeleteVolume: failed to get proxmox cluster", "cluster", vol.Cluster())

		return nil, status.Error(codes.Internal, err.Error())
	}

	err = deleteReplication(ctx, cl, vol, d.vmID)
	if err != nil {
		klog.ErrorS(err, "DeleteVolume: failed to delete replication", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, status.Error(codes.Internal, fmt.Sprintf("failed to delete replication: %s, %v", vol.VolumeID(), err))
	}

	_, err = d.checkVolume(ctx, vol)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			klog.V(3).InfoS("DeleteVolume: zone or volume not found", "volumeID", vol.VolumeID())

			// A retry after the record of a deleted volume could not be
			// dropped finishes the job here.
			if err := d.settleDeletedCopy(ctx, "DeleteVolume", cl, vol); err != nil {
				return nil, err
			}

			return &csi.DeleteVolumeResponse{}, nil
		}

		klog.ErrorS(err, "DeleteVolume: failed to check volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	node := vol.Node()
	if node == "" {
		if node, err = getNodeForVolume(ctx, cl, vol); err != nil {
			klog.ErrorS(err, "DeleteVolume: failed to get node for volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

			return nil, status.Error(codes.Internal, fmt.Sprintf("failed to get node for volume: %s, %v", vol.VolumeID(), err))
		}
	}

	// Note the copy recorded for the volume before deleting it, so that only
	// that record is dropped afterwards, never a later claim of the target.
	// The volume is deleted even when the record cannot be read.
	copyClaim, copyErr := d.copyTasks.Lookup(ctx, vol)

	mc := metrics.NewMetricContext("deleteVolume")
	if err := toolsproxmox.DeleteStorageVolume(ctx, cl, node, vol.Storage(), vol.Disk()); mc.ObserveRequest(err) != nil {
		klog.ErrorS(err, "DeleteVolume: failed to delete volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, status.Error(codes.Internal, fmt.Sprintf("failed to delete volume: %s, %v", vol.VolumeID(), err))
	}

	// A copy into the deleted volume, if one was recorded, is moot now.
	if err := d.forgetCopy(ctx, "DeleteVolume", vol, copyClaim, copyErr); err != nil {
		return nil, err
	}

	klog.V(3).InfoS("DeleteVolume: volume deleted", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

	return &csi.DeleteVolumeResponse{}, nil
}

// ControllerGetCapabilities get controller capabilities.
func (d *ControllerService) ControllerGetCapabilities(_ context.Context, _ *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	klog.V(4).InfoS("ControllerGetCapabilities: called")

	caps := make([]*csi.ControllerServiceCapability, 0, len(controllerCaps))

	for _, rpc := range controllerCaps {
		c := &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: rpc,
				},
			},
		}
		caps = append(caps, c)
	}

	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}

// ControllerPublishVolume publish a volume
func (d *ControllerService) ControllerPublishVolume(ctx context.Context, request *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	klog.V(4).InfoS("ControllerPublishVolume: called", "args", protosanitizer.StripSecrets(request))

	n, err := utilsnode.ParseNodeID(request.GetNodeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if request.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "VolumeCapability must be provided")
	}

	vol, err := volume.NewVolumeFromVolumeID(request.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		klog.ErrorS(err, "ControllerPublishVolume: failed to get proxmox cluster", "cluster", vol.Cluster())

		return nil, status.Error(codes.Internal, err.Error())
	}

	paramsVAC, err := d.getCurrentVolumeAttributesClassParameters(ctx, vol, request.GetVolumeId())
	if err != nil {
		klog.ErrorS(err, "ControllerPublishVolume: failed to get volume attributes class parameters", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	params, err := ExtractParameters(request.GetVolumeContext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	klog.V(5).InfoS("ControllerPublishVolume: parameters", "parameters", params, "modifyParameters", paramsVAC)

	if request.GetReadonly() {
		params.ReadOnly = new(true)
	}

	id, err := n.GetVMID()
	if err != nil || id == 0 {
		klog.V(5).InfoS("ControllerPublishVolume: VM ID not found in NodeID, will lookup by node name", "nodeID", n.String())

		id, _, err = d.getVMIDbyNode(ctx, n.GetNodeName())
		if err != nil {
			return nil, err
		}
	}

	size, err := d.checkVolume(ctx, vol)
	if err != nil {
		klog.ErrorS(err, "ControllerPublishVolume: failed to check volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	d.vmLocks.Lock(n.GetNodeName())
	defer d.vmLocks.Unlock(n.GetNodeName())

	if params.Replicate {
		err = migrateReplication(ctx, cl, id, vol, d.vmID)
		if err != nil {
			klog.ErrorS(err, "ControllerPublishVolume: failed to migrate/sync replication", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	// The volume context is immutable and only holds the parameters known at CreateVolume,
	// so the current VolumeAttributesClass takes precedence over it.
	options := params.ToCFG()
	maps.Copy(options, paramsVAC.ToCFG())

	mc := metrics.NewMetricContext("attachVolume")

	pvInfo, err := attachVolume(ctx, cl, id, vol, options)
	if mc.ObserveRequest(err) != nil {
		klog.ErrorS(err, "ControllerPublishVolume: failed to attach volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

		return nil, status.Error(codes.Internal, err.Error())
	}

	if size < params.ResizeSizeBytes {
		klog.V(5).InfoS("ControllerPublishVolume: expandVolume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

		mc := metrics.NewMetricContext("expandVolume")

		device := deviceNamePrefix + pvInfo["lun"]
		if err = resizeVMDisk(ctx, cl, vol.Node(), id, device, fmt.Sprintf("%dM", params.ResizeSizeBytes/MiB)); mc.ObserveRequest(err) != nil {
			klog.ErrorS(err, "ControllerPublishVolume: failed to resize vm disk", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

			return nil, status.Error(codes.Internal, err.Error())
		}

		pvInfo[resizeRequired] = "true" // nolint: goconst
	}

	klog.V(3).InfoS("ControllerPublishVolume: volume published", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "nodeID", n.String())

	return &csi.ControllerPublishVolumeResponse{PublishContext: pvInfo}, nil
}

// ControllerUnpublishVolume unpublish a volume
func (d *ControllerService) ControllerUnpublishVolume(ctx context.Context, request *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	klog.V(4).InfoS("ControllerUnpublishVolume: called", "args", protosanitizer.StripSecrets(request))

	n, err := utilsnode.ParseNodeID(request.GetNodeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	vol, err := volume.NewVolumeFromVolumeID(request.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		klog.ErrorS(err, "ControllerUnpublishVolume: failed to get proxmox cluster", "cluster", vol.Cluster())

		return nil, status.Error(codes.Internal, err.Error())
	}

	_, err = d.checkVolume(ctx, vol)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			klog.V(3).InfoS("ControllerUnpublishVolume: zone or volume not found", "volumeID", vol.VolumeID())

			return &csi.ControllerUnpublishVolumeResponse{}, nil
		}

		klog.ErrorS(err, "ControllerUnpublishVolume: failed to check volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	id, err := n.GetVMID()
	if err != nil || id == 0 {
		klog.V(5).InfoS("ControllerUnpublishVolume: VM ID not found in NodeID, will lookup by node name", "nodeID", n.String())

		id, _, err = d.getVMIDbyNode(ctx, n.GetNodeName())
		if err != nil {
			if k8serrors.IsNotFound(err) {
				klog.V(3).InfoS("ControllerUnpublishVolume: VM not found for node, assuming volume is already unpublished", "nodeID", n.String())

				return &csi.ControllerUnpublishVolumeResponse{}, nil
			}

			return nil, err
		}
	}

	d.vmLocks.Lock(n.GetNodeName())
	defer d.vmLocks.Unlock(n.GetNodeName())

	mc := metrics.NewMetricContext("detachVolume")
	if err := detachVolume(ctx, cl, id, vol); mc.ObserveRequest(err) != nil {
		klog.ErrorS(err, "ControllerUnpublishVolume: failed to detach volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

		return nil, status.Error(codes.Internal, err.Error())
	}

	if err := waitDetachVolume(ctx, cl, id, vol); err != nil {
		klog.ErrorS(err, "ControllerUnpublishVolume: failed to wait for volume detachment", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

		return nil, status.Error(codes.Internal, err.Error())
	}

	klog.V(3).InfoS("ControllerUnpublishVolume: volume unpublished", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "nodeID", n.String())

	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ValidateVolumeCapabilities validate volume capabilities
func (d *ControllerService) ValidateVolumeCapabilities(_ context.Context, request *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	klog.V(4).InfoS("ValidateVolumeCapabilities: called", "args", protosanitizer.StripSecrets(request))

	return nil, status.Error(codes.Unimplemented, "")
}

// ListVolumes list volumes
func (d *ControllerService) ListVolumes(_ context.Context, request *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	klog.V(4).InfoS("ListVolumes: called", "args", protosanitizer.StripSecrets(request))

	return nil, status.Error(codes.Unimplemented, "")
}

// GetCapacity get capacity
func (d *ControllerService) GetCapacity(ctx context.Context, request *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	klog.V(6).InfoS("GetCapacity: called", "args", protosanitizer.StripSecrets(request))

	topology := request.GetAccessibleTopology()
	if topology != nil {
		region, zone := GetNodeTopology(topology.GetSegments())
		storageID := request.GetParameters()[StorageIDKey]

		if region == "" || storageID == "" {
			return nil, status.Error(codes.InvalidArgument, "region and storage must be provided")
		}

		cl, err := d.pxpool.Get(region)
		if err != nil {
			klog.ErrorS(err, "GetCapacity: failed to get proxmox cluster", "cluster", region)

			return nil, status.Error(codes.Internal, err.Error())
		}

		storageConfig, err := storageResource(ctx, cl, storageID)
		if err != nil {
			klog.ErrorS(err, "GetCapacity: failed to get proxmox storage config", "cluster", region, "storageID", storageID)

			return nil, status.Error(codes.Internal, err.Error())
		}

		if zone == "" {
			if storageConfig.Shared == 0 {
				return nil, status.Error(codes.InvalidArgument, "zone must be provided")
			}

			zones, err := storageNodes(ctx, cl, storageID)
			if err != nil {
				klog.ErrorS(err, "GetCapacity: failed to get zones with storage", "cluster", region, "storage", storageID)

				return nil, status.Errorf(codes.Internal, "failed to get zones with storage %s: %v", storageID, err)
			}

			if len(zones) == 0 {
				klog.ErrorS(err, "GetCapacity: failed to find best zone: no nodes with the storage", "cluster", region, "storage", storageID)

				return nil, status.Errorf(codes.NotFound, "failed to find best zone: no nodes with the storage %s", storageID)
			}

			zone = zones[0]
		}

		node, err := resolveNode(ctx, d.pxpool, region, zone, "zone")
		if err != nil {
			klog.ErrorS(err, "GetCapacity: failed to resolve zone", "cluster", region, "zone", zone)

			return nil, err
		}

		availableCapacity := int64(0)
		key := strings.Join([]string{region, zone, storageID}, "/")

		if v, ok := d.storageCapacity.Get(key); ok {
			if capacity, ok := v.(int64); ok {
				availableCapacity = capacity
			}
		}

		if availableCapacity == 0 {
			mc := metrics.NewMetricContext("storageStatus")

			storageStatus, err := cl.Nodes(node).Storage().Status(ctx, storageID)
			if mc.ObserveRequest(err) != nil {
				klog.ErrorS(err, "GetCapacity: failed to get storage status", "cluster", region, "storageID", storageID, "storageConfig", storageConfig)

				if !proxmoxrest.IsNotFound(err) {
					return nil, status.Error(codes.Internal, err.Error())
				}
			} else {
				availableCapacity = storageStatus.AvailableSpace
				d.storageCapacity.SetDefault(key, availableCapacity)
			}
		}

		klog.V(6).InfoS("GetCapacity: collected", "region", region, "zone", zone, "storageID", storageID, "size", availableCapacity)

		return &csi.GetCapacityResponse{
			AvailableCapacity: availableCapacity,
		}, nil
	}

	return nil, status.Error(codes.InvalidArgument, "no topology specified")
}

// CreateSnapshot create a snapshot
func (d *ControllerService) CreateSnapshot(ctx context.Context, request *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	klog.V(4).InfoS("CreateSnapshot: called", "args", protosanitizer.StripSecrets(request))

	vol, err := volume.NewVolumeFromVolumeID(request.GetSourceVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	name := request.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "Name must be provided")
	}

	params := request.GetParameters()
	if params == nil {
		params = map[string]string{}
	}

	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		klog.ErrorS(err, "CreateSnapshot: failed to get proxmox cluster", "cluster", vol.Cluster())

		return nil, status.Error(codes.Internal, err.Error())
	}

	storages, err := cl.Storage().List(ctx, pxstorage.ListFilter{StorageID: vol.Storage()})
	if err == nil && len(storages) == 0 {
		err = fmt.Errorf("proxmox storage config %s %w", vol.Storage(), errStorageNotFound)
	}

	if err != nil {
		klog.ErrorS(err, "CreateSnapshot: failed to get proxmox storage config", "cluster", vol.Cluster(), "storageID", vol.Storage())

		return nil, status.Error(codes.Internal, err.Error())
	}

	storageConfig := &storages[0]

	switch storageConfig.Type {
	case "cifs", "pbs":
		err = status.Error(codes.Internal, "storage type cifs, pbs do not support snapshot")
		klog.ErrorS(err, "CreateSnapshot: unsupported storage type for snapshot", "cluster", vol.Cluster(), "storageID", vol.Storage(), "storageType", storageConfig.Type)

		return nil, err

	case "rbd":
		err = status.Error(codes.Internal, "storage type rbd(ceph) does not support snapshot")
		klog.ErrorS(err, "CreateSnapshot: unsupported storage type for snapshot", "cluster", vol.Cluster(), "storageID", vol.Storage(), "storageType", storageConfig.Type)

		return nil, err
	}

	if storageConfig.Shared {
		err = status.Error(codes.Internal, "shared storage does not support snapshot")
		klog.ErrorS(err, "CreateSnapshot: unsupported storage type for snapshot", "cluster", vol.Cluster(), "storageID", vol.Storage(), "storageType", storageConfig.Type)

		return nil, err
	}

	_, err = d.checkVolume(ctx, vol)
	if err != nil {
		klog.ErrorS(err, "CreateSnapshot: failed to check volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	if vol.Node() == "" {
		node, err := getNodeForVolume(ctx, cl, vol)
		if err != nil {
			klog.ErrorS(err, "CreateSnapshot: failed to get node for volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

			return nil, status.Error(codes.Internal, fmt.Sprintf("failed to get node for volume: %s, %v", vol.VolumeID(), err))
		}

		vol.SetNode(node)
	}

	snapshotID := vol.CopyVolume(fmt.Sprintf("vm-%d-%s", d.vmID, name))

	if params["zone"] != "" {
		targetNode, zoneErr := resolveNode(ctx, d.pxpool, vol.Cluster(), params["zone"], "zone")
		if zoneErr != nil {
			klog.ErrorS(zoneErr, "CreateSnapshot: failed to resolve zone in parameters", "cluster", vol.Cluster(), "zone", params["zone"])

			return nil, zoneErr
		}

		if len(storageConfig.Nodes) > 0 && !slices.Contains(storageConfig.Nodes, targetNode) {
			zoneErr := status.Error(codes.InvalidArgument, "zone specified in parameters is not valid for the storage")
			klog.ErrorS(zoneErr, "CreateSnapshot: invalid zone in parameters", "cluster", vol.Cluster(), "storageID", vol.Storage(), "zone", params["zone"])

			return nil, zoneErr
		}

		// The label stays in the snapshot ID, the copy goes to its node.
		snapshotID.SetZone(params["zone"])
		snapshotID.SetNode(targetNode)
	}

	klog.V(5).InfoS("CreateSnapshot", "storageConfig", storageConfig, "volumeID", vol.VolumeID(), "snapshotID", snapshotID.VolumeID(), "params", params)

	// Proxmox lists a copy's target before the copy has written it: a retry
	// must not report a listed target as a ready snapshot.
	if err = copyGRPCError(d.copyTasks.Check(ctx, cl, snapshotID)); err != nil {
		klog.V(3).InfoS("CreateSnapshot: snapshot copy is not finished", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "snapshotID", snapshotID.VolumeID(), "reason", err)

		return nil, err
	}

	size, err := getVolumeSize(ctx, cl, snapshotID)
	if err == nil {
		// The target is listed: check again for a copy claimed since the
		// first check, so the readiness decision covers the target read.
		if err = copyGRPCError(d.copyTasks.Check(ctx, cl, snapshotID)); err != nil {
			klog.V(3).InfoS("CreateSnapshot: snapshot copy is not finished", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "snapshotID", snapshotID.VolumeID(), "reason", err)

			return nil, err
		}

		// A failed copy may have been removed since the read: read again,
		// and copy again if the target is gone.
		size, err = getVolumeSize(ctx, cl, snapshotID)
	}

	if err != nil {
		if err.Error() != ErrorNotFound {
			klog.ErrorS(err, "CreateSnapshot: failed to check volume", "cluster", vol.Cluster(), "snapshotID", snapshotID.VolumeID())

			return nil, status.Error(codes.Internal, err.Error())
		}

		err = copyGRPCError(d.copyTasks.Copy(ctx, cl, vol, snapshotID))
		if err != nil {
			klog.ErrorS(err, "CreateSnapshot: failed to create snapshot", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "snapshotID", snapshotID.VolumeID())

			return nil, err
		}

		size, err = getVolumeSize(ctx, cl, snapshotID)
		if err != nil {
			klog.ErrorS(err, "CreateSnapshot: failed to get snapshots after creation", "cluster", vol.Cluster(), "snapshotID", snapshotID.VolumeID())

			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	klog.V(3).InfoS("CreateSnapshot: snapshot created", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "snapshotID", snapshotID.VolumeID())

	return &csi.CreateSnapshotResponse{
		Snapshot: &csi.Snapshot{
			CreationTime:   timestamppb.New(time.Now()),
			SnapshotId:     snapshotID.VolumeID(),
			SourceVolumeId: vol.VolumeID(),
			SizeBytes:      size,
			ReadyToUse:     size > 0,
		},
	}, nil
}

// DeleteSnapshot delete a snapshot
func (d *ControllerService) DeleteSnapshot(ctx context.Context, request *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	klog.V(4).InfoS("DeleteSnapshot: called", "args", protosanitizer.StripSecrets(request))

	vol, err := volume.NewVolumeFromVolumeID(request.GetSnapshotId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		klog.ErrorS(err, "DeleteSnapshot: failed to get proxmox cluster", "cluster", vol.Cluster())

		return nil, status.Error(codes.Internal, err.Error())
	}

	_, err = d.checkVolume(ctx, vol)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			klog.V(3).InfoS("DeleteSnapshot: zone or volume not found", "volumeID", vol.VolumeID())

			// A retry after the record of a deleted volume could not be
			// dropped finishes the job here.
			if err := d.settleDeletedCopy(ctx, "DeleteSnapshot", cl, vol); err != nil {
				return nil, err
			}

			return &csi.DeleteSnapshotResponse{}, nil
		}

		klog.ErrorS(err, "DeleteSnapshot: failed to check volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	node := vol.Node()
	if node == "" {
		if node, err = getNodeForVolume(ctx, cl, vol); err != nil {
			klog.ErrorS(err, "DeleteSnapshot: failed to get node for volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

			return nil, status.Error(codes.Internal, fmt.Sprintf("failed to get node for volume: %s, %v", vol.VolumeID(), err))
		}
	}

	// Note the copy recorded for the volume before deleting it, so that only
	// that record is dropped afterwards, never a later claim of the target.
	// The volume is deleted even when the record cannot be read.
	copyClaim, copyErr := d.copyTasks.Lookup(ctx, vol)

	mc := metrics.NewMetricContext("deleteVolume")
	if err := toolsproxmox.DeleteStorageVolume(ctx, cl, node, vol.Storage(), vol.Disk()); mc.ObserveRequest(err) != nil {
		klog.ErrorS(err, "DeleteSnapshot: failed to delete volume", "cluster", vol.Cluster(), "volumeName", vol.Disk())

		return nil, status.Error(codes.Internal, fmt.Sprintf("failed to delete volume: %s", vol.Disk()))
	}

	// A copy into the deleted volume, if one was recorded, is moot now.
	if err := d.forgetCopy(ctx, "DeleteSnapshot", vol, copyClaim, copyErr); err != nil {
		return nil, err
	}

	klog.V(3).InfoS("DeleteSnapshot: snapshot deleted", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

	return &csi.DeleteSnapshotResponse{}, nil
}

// ListSnapshots list snapshots
func (d *ControllerService) ListSnapshots(_ context.Context, request *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	klog.V(4).InfoS("ListSnapshots: called", "args", protosanitizer.StripSecrets(request))

	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerExpandVolume expand a volume
func (d *ControllerService) ControllerExpandVolume(ctx context.Context, request *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	klog.V(4).InfoS("ControllerExpandVolume: called", "args", protosanitizer.StripSecrets(request))

	capacityRange := request.GetCapacityRange()
	if capacityRange == nil {
		return nil, status.Error(codes.InvalidArgument, "CapacityRange must be provided")
	}

	volSizeBytes := RoundUpSizeBytes(capacityRange.GetRequiredBytes(), MinChunkSizeBytes)
	maxVolSize := capacityRange.GetLimitBytes()

	if maxVolSize > 0 && maxVolSize < volSizeBytes {
		return nil, status.Error(codes.OutOfRange, "after round-up, volume size exceeds the limit specified")
	}

	vol, err := volume.NewVolumeFromVolumeID(request.GetVolumeId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		klog.ErrorS(err, "ControllerExpandVolume: failed to get proxmox cluster", "cluster", vol.Cluster())

		return nil, status.Error(codes.Internal, err.Error())
	}

	_, err = d.checkVolume(ctx, vol)
	if err != nil {
		klog.ErrorS(err, "ControllerExpandVolume: failed to check volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	// FIXME: check current size and skip resize if not needed

	id, lun, err := getVMByAttachedVolume(ctx, cl, vol)
	if err != nil || id == 0 {
		if errors.Is(err, errVirtualMachineNotFound) {
			klog.V(3).InfoS("ControllerExpandVolume: volume is not published, cannot resize unpublished volumeID", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

			return nil, status.Error(codes.Internal, "cannot resize unpublished")
		}

		klog.ErrorS(err, "ControllerExpandVolume: failed to get vm by attached volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, status.Error(codes.Internal, err.Error())
	}

	mc := metrics.NewMetricContext("expandVolume")

	device := deviceNamePrefix + strconv.Itoa(lun)
	if err = resizeVMDisk(ctx, cl, vol.Node(), id, device, fmt.Sprintf("%dM", volSizeBytes/MiB)); mc.ObserveRequest(err) != nil {
		klog.ErrorS(err, "ControllerExpandVolume: failed to resize vm disk", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

		return nil, status.Error(codes.Internal, err.Error())
	}

	klog.V(3).InfoS("ControllerExpandVolume: volume expanded", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id, "size", volSizeBytes)

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         volSizeBytes,
		NodeExpansionRequired: true,
	}, nil
}

// ControllerGetVolume get a volume
func (d *ControllerService) ControllerGetVolume(_ context.Context, request *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	klog.V(4).InfoS("ControllerGetVolume: called", "args", protosanitizer.StripSecrets(request))

	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerModifyVolume modify a volume
func (d *ControllerService) ControllerModifyVolume(ctx context.Context, request *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	klog.V(4).InfoS("ControllerModifyVolume: called", "args", protosanitizer.StripSecrets(request))

	volumeID := request.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "VolumeID must be provided")
	}

	params, err := ExtractModifyVolumeParameters(request.GetMutableParameters())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	vol, err := volume.NewVolumeFromVolumeID(volumeID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		klog.ErrorS(err, "ControllerModifyVolume: failed to get proxmox cluster", "cluster", vol.Cluster())

		return nil, status.Error(codes.Internal, err.Error())
	}

	_, err = d.checkVolume(ctx, vol)
	if err != nil {
		klog.ErrorS(err, "ControllerModifyVolume: failed to check volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, err
	}

	id, _, err := getVMByAttachedVolume(ctx, cl, vol)
	if err != nil || id == 0 {
		if errors.Is(err, errVirtualMachineNotFound) {
			klog.V(3).InfoS("ControllerModifyVolume: volume is not published, cannot modify unpublished volumeID", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

			return nil, status.Error(codes.NotFound, "volume is not published")
		}

		klog.ErrorS(err, "ControllerModifyVolume: failed to get vm by attached volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return nil, status.Error(codes.Internal, err.Error())
	}

	klog.V(5).InfoS("ControllerModifyVolume: update volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id, "parameters", params.ToCFG())

	mc := metrics.NewMetricContext("updateVolume")
	if err = updateVolume(ctx, cl, id, vol, params.ToCFG()); mc.ObserveRequest(err) != nil {
		klog.ErrorS(err, "ControllerModifyVolume: failed to update volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

		return nil, status.Error(codes.Internal, err.Error())
	}

	klog.V(3).InfoS("ControllerModifyVolume: volume modified", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "vmID", id)

	return &csi.ControllerModifyVolumeResponse{}, nil
}

func (d *ControllerService) getVMIDbyNode(ctx context.Context, nodeName string) (int, string, error) { // nolint:unparam
	node, err := d.kclient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return 0, "", err
	}

	id, err := ProxmoxVMIDbyNode(node)
	if err != nil {
		if d.Provider == csiconfig.ProviderCapmox {
			id, region, err := findVMByUUID(ctx, d.pxpool, node.Status.NodeInfo.SystemUUID)
			if err != nil {
				return 0, "", status.Error(codes.Internal, err.Error())
			}

			return id, region, nil
		}

		klog.InfoS("failed to get proxmox VMID from ProviderID", "nodeID", nodeName, "providerID", node.Spec.ProviderID)

		id, region, err := findVMByNode(ctx, d.pxpool, node)
		if err != nil {
			klog.ErrorS(err, "failed to get vm ref by nodeID", "nodeID", nodeName)

			return 0, "", status.Error(codes.Internal, err.Error())
		}

		return id, region, nil
	}

	return id, "", nil
}

// getCurrentVolumeAttributesClassParameters returns the parameters of the current VolumeAttributesClass of the volume.
// It is read from the PersistentVolume, external-provisioner and external-resizer set it there only after
// CreateVolume or ControllerModifyVolume succeed. The class in the PersistentVolumeClaim spec may be pending or infeasible.
func (d *ControllerService) getCurrentVolumeAttributesClassParameters(ctx context.Context, vol *volume.Volume, volumeID string) (ModifyVolumeParameters, error) {
	if vol.PV() == "" {
		return ModifyVolumeParameters{}, nil
	}

	pv, err := d.kclient.CoreV1().PersistentVolumes().Get(ctx, vol.PV(), metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return ModifyVolumeParameters{}, nil
		}

		return ModifyVolumeParameters{}, status.Error(codes.Internal, err.Error())
	}

	if pv.Spec.CSI == nil || pv.Spec.CSI.VolumeHandle != volumeID || pv.Spec.VolumeAttributesClassName == nil {
		return ModifyVolumeParameters{}, nil
	}

	vac, err := d.kclient.StorageV1().VolumeAttributesClasses().Get(ctx, *pv.Spec.VolumeAttributesClassName, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Do not block the publish, the workload can run without the class parameters.
			klog.InfoS("Warning: VolumeAttributesClass not found, its parameters are not applied to the volume",
				"cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "PV", pv.Name, "volumeAttributesClass", *pv.Spec.VolumeAttributesClassName)

			return ModifyVolumeParameters{}, nil
		}

		return ModifyVolumeParameters{}, status.Error(codes.Internal, err.Error())
	}

	params, err := ExtractModifyVolumeParameters(vac.Parameters)
	if err != nil {
		return ModifyVolumeParameters{}, status.Error(codes.InvalidArgument, err.Error())
	}

	return params, nil
}

func (d *ControllerService) checkVolume(ctx context.Context, vol *volume.Volume) (int64, error) {
	cl, err := d.pxpool.Get(vol.Cluster())
	if err != nil {
		return 0, status.Error(codes.Internal, err.Error())
	}

	if vol.Zone() != "" {
		node, err := resolveNode(ctx, d.pxpool, vol.Cluster(), vol.Zone(), "zone")
		if err != nil {
			return 0, err
		}

		// The zone label stays in the volume ID, Proxmox API calls use the
		// node name.
		vol.SetNode(node)
	}

	// Check shared storage volumes across all nodes in the cluster
	if vol.Node() == "" {
		probeVol, err := volume.NewVolumeFromVolumeID(vol.VolumeID())
		if err != nil {
			return 0, status.Error(codes.Internal, err.Error())
		}

		nodes, err := storageNodes(ctx, cl, probeVol.Storage())
		if err != nil {
			return 0, status.Error(codes.Internal, err.Error())
		}

		for _, n := range nodes {
			probeVol.SetNode(n)

			size, err := getVolumeSize(ctx, cl, probeVol)
			if err != nil {
				if err.Error() == ErrorNotFound {
					continue
				}

				return 0, status.Error(codes.Internal, err.Error())
			}

			klog.V(5).InfoS("checkVolume: determined node for volume", "cluster", vol.Cluster(), "volumeID", vol.VolumeID(), "node", n)

			return size, nil
		}

		return 0, status.Errorf(codes.NotFound, "volume %s not found in any node for storage %s", vol.VolumeID(), vol.Storage())
	}

	size, err := getVolumeSize(ctx, cl, vol)
	if err != nil {
		if err.Error() == ErrorNotFound {
			return 0, status.Errorf(codes.NotFound, "volume %s not found", vol.VolumeID())
		}

		return 0, status.Error(codes.Internal, err.Error())
	}

	return size, nil
}

// copyGRPCError turns an error of a copytask.Tracker into a gRPC status:
// Unavailable while the copy runs, so the sidecar retries, else Internal.
func copyGRPCError(err error) error {
	if err == nil {
		return nil
	}

	if errors.Is(err, copytask.ErrRunning) {
		return status.Error(codes.Unavailable, err.Error())
	}

	return status.Error(codes.Internal, err.Error())
}

// forgetCopy drops the copy record claim noted for vol before op deleted
// it, or reports lookupErr, the failure to note it. A record that cannot
// be dropped fails the request: its retry finds vol gone and drops the
// record then (see settleDeletedCopy).
func (d *ControllerService) forgetCopy(ctx context.Context, op string, vol *volume.Volume, claim *copytask.Claim, lookupErr error) error {
	err := lookupErr
	if err == nil {
		err = d.copyTasks.Forget(ctx, claim)
	}

	if err != nil {
		klog.ErrorS(err, op+": volume deleted, failed to delete copy task record", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

		return status.Errorf(codes.Internal, "volume %s deleted, failed to delete its copy task record: %v", vol.VolumeID(), err)
	}

	return nil
}

// settleDeletedCopy settles the copy record left for vol, a volume op
// found already deleted. The record may be a later copy's claim, so it
// is not just dropped: a copy that ended is settled as Check settles it,
// and while a copy runs the delete is retried, to delete what it writes.
func (d *ControllerService) settleDeletedCopy(ctx context.Context, op string, cl *proxmoxrest.Client, vol *volume.Volume) error {
	// A record of the same disk in another zone is not vol's to settle.
	claim, err := d.copyTasks.Lookup(ctx, vol)
	if err == nil && claim == nil {
		return nil
	}

	if err == nil {
		err = d.copyTasks.Check(ctx, cl, vol)
	}

	if _, failed := errors.AsType[*copytask.FailedError](err); err == nil || failed {
		return nil
	}

	klog.ErrorS(err, op+": failed to settle copy task record", "cluster", vol.Cluster(), "volumeID", vol.VolumeID())

	return copyGRPCError(err)
}
