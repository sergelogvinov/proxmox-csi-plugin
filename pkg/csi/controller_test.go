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

package csi_test

import (
	"fmt"
	"maps"
	"strconv"
	"testing"

	proto "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/csi"
	testcluster "github.com/sergelogvinov/proxmox-csi-plugin/test/cluster"

	corev1 "k8s.io/api/core/v1"
	clientkubernetes "k8s.io/client-go/kubernetes"
)

var _ proto.ControllerServer = (*csi.ControllerService)(nil)

type baseCSITestSuite struct {
	suite.Suite

	s    *csi.ControllerService
	fake *fakeapi.Cluster
}

type configTestCase struct {
	name   string
	config string
}

func getTestConfigs() []configTestCase {
	return []configTestCase{
		{
			name:   "CapMoxProvider",
			config: "../../test/config/cluster-config-2.yaml",
		},
		{
			name:   "DefaultProvider",
			config: "../../test/config/cluster-config-1.yaml",
		},
	}
}

func (ts *baseCSITestSuite) setupTestSuite(t *testing.T, config string) error {
	kclient := testcluster.SetupFakeKubernetesClient(t)

	px, err := csi.NewControllerService(kclient, config)
	if err != nil {
		return fmt.Errorf("failed to create controller service: %v", err)
	}

	ts.s = px
	ts.s.Init()

	return nil
}

// TestSuiteCSI runs all test configurations
func TestSuiteCSI(t *testing.T) {
	configs := getTestConfigs()
	for _, cfg := range configs {
		// Create a new test suite for each configuration
		ts := &baseCSITestSuite{}

		// Run the suite with the current configuration
		suite.Run(t, &configuredTestSuite{
			baseCSITestSuite: ts,
			configCase:       cfg,
		})
	}
}

// configuredTestSuite wraps the base suite with a specific configuration
type configuredTestSuite struct {
	*baseCSITestSuite

	configCase configTestCase
}

func (ts *configuredTestSuite) SetupTest() {
	err := ts.setupTestSuite(ts.T(), ts.configCase.config)
	if err != nil {
		ts.T().Fatalf("Failed to setup test suite: %v", err)
	}

	ts.fake = testcluster.SetupFakeCluster(ts.T(), ts.s.ProxmoxPool())
}

func TestNewControllerService(t *testing.T) {
	service, err := csi.NewControllerService(&clientkubernetes.Clientset{}, "fake-file")
	assert.NotNil(t, err)
	assert.Nil(t, service)
	assert.Equal(t, "failed to read config: error reading fake-file: open fake-file: no such file or directory", err.Error())

	service, err = csi.NewControllerService(&clientkubernetes.Clientset{}, "../../hack/testdata/cloud-config.yaml")
	assert.Nil(t, err)
	assert.NotNil(t, service)
}

//nolint:dupl
func (ts *configuredTestSuite) TestCreateVolume() {
	// Proxmox VE refuses GET /storage/{storage} to a token without Datastore.Allocate.
	ts.fake.FailRequests("GET /storage/{storage}", fakeapi.WithFaultMessage("Permission check failed"))

	volcap := &proto.VolumeCapability{
		AccessMode: &proto.VolumeCapability_AccessMode{
			Mode: proto.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
		AccessType: &proto.VolumeCapability_Mount{
			Mount: &proto.VolumeCapability_MountVolume{
				FsType: "ext4",
			},
		},
	}
	volParam := map[string]string{
		"storage": "local-lvm",
	}
	volParamDefaults := map[string]string{
		"backup":    "0",
		"iothread":  "1",
		"storage":   "local-lvm",
		"replicate": "0",
	}
	volsize := &proto.CapacityRange{
		RequiredBytes: 1,
		LimitBytes:    100 * 1024 * 1024 * 1024,
	}
	topology := &proto.TopologyRequirement{
		Preferred: []*proto.Topology{
			{
				Segments: map[string]string{
					corev1.LabelTopologyRegion: "region",
					corev1.LabelTopologyZone:   "zone",
				},
			},
		},
	}

	tests := []struct {
		msg           string
		request       *proto.CreateVolumeRequest
		expected      *proto.CreateVolumeResponse
		expectedError error
	}{
		{
			msg: "EmptyVolumeName",
			request: &proto.CreateVolumeRequest{
				Name:                      "",
				VolumeCapabilities:        []*proto.VolumeCapability{volcap},
				Parameters:                volParam,
				CapacityRange:             volsize,
				AccessibilityRequirements: topology,
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeName must be provided"),
		},
		{
			msg: "VolumeCapabilities",
			request: &proto.CreateVolumeRequest{
				Name:                      "volume-id",
				Parameters:                volParam,
				CapacityRange:             volsize,
				AccessibilityRequirements: topology,
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeCapabilities must be provided"),
		},
		{
			msg: "VolumeParametersStorage",
			request: &proto.CreateVolumeRequest{
				Name:                      "volume-id",
				Parameters:                map[string]string{},
				VolumeCapabilities:        []*proto.VolumeCapability{volcap},
				CapacityRange:             volsize,
				AccessibilityRequirements: topology,
			},
			expectedError: status.Error(codes.InvalidArgument, "parameter storage must be provided"),
		},
		{
			msg: "VolumeParametersBlockSize",
			request: &proto.CreateVolumeRequest{
				Name: "volume-id",
				Parameters: map[string]string{
					"storage":   "local-lvm",
					"blockSize": "abc",
				},
				VolumeCapabilities:        []*proto.VolumeCapability{volcap},
				CapacityRange:             volsize,
				AccessibilityRequirements: topology,
			},
			expectedError: status.Error(codes.InvalidArgument, "parameters blockSize must be a number"),
		},
		{
			msg: "VolumeParametersInodeSize",
			request: &proto.CreateVolumeRequest{
				Name: "volume-id",
				Parameters: map[string]string{
					"storage":   "local-lvm",
					"inodeSize": "abc",
				},
				VolumeCapabilities:        []*proto.VolumeCapability{volcap},
				CapacityRange:             volsize,
				AccessibilityRequirements: topology,
			},
			expectedError: status.Error(codes.InvalidArgument, "parameters inodeSize must be a number"),
		},
		{
			msg: "StorageNotFound",
			request: &proto.CreateVolumeRequest{
				Name: "volume-id",
				Parameters: map[string]string{
					"storage": "fake-storage",
				},
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.NotFound, "proxmox storage config fake-storage not found or not visible"),
		},
		{
			msg: "RegionZone",
			request: &proto.CreateVolumeRequest{
				Name:               "volume-id",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
			},
			expectedError: status.Error(codes.Internal, "cannot find best region"),
		},
		{
			msg: "EmptyZoneLocalStorage",
			request: &proto.CreateVolumeRequest{
				Name:               "volume-id",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.InvalidArgument, "zone must be provided"),
		},
		{
			msg: "EmptyRegion",
			request: &proto.CreateVolumeRequest{
				Name:               "volume-id",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyZone: "zone",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.Internal, "cannot find best region"),
		},
		{
			msg: "UnknownRegion",
			request: &proto.CreateVolumeRequest{
				Name:               "volume-id",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "unknown-region",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "NonSupportZonalSMB",
			request: &proto.CreateVolumeRequest{
				Name: "volume-smb",
				Parameters: map[string]string{
					"storage": "smb",
				},
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.Internal, "error: shared storage type cifs, pbs are not supported"),
		},
		{
			msg: "SupportZonalRBD",
			request: &proto.CreateVolumeRequest{
				Name: "volume-rbd",
				Parameters: map[string]string{
					"storage": "rbd",
				},
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
							},
						},
					},
				},
			},
			expected: &proto.CreateVolumeResponse{
				Volume: &proto.Volume{
					VolumeId: "cluster-1//rbd/9999/vm-9999-volume-rbd.raw",
					VolumeContext: func() map[string]string {
						vc := maps.Clone(volParamDefaults)
						vc["storage"] = "rbd"

						return vc
					}(),
					CapacityBytes: csi.MinChunkSizeBytes,
					AccessibleTopology: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-2",
							},
						},
					},
				},
			},
		},
		{
			msg: "ReplicateZonesEmpty",
			request: &proto.CreateVolumeRequest{
				Name: "volume-replicate",
				Parameters: map[string]string{
					"storage":   "zfs",
					"replicate": "true",
				},
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.InvalidArgument, "parameter replicateZones must be provided in replication mode"),
		},
		{
			msg: "ReplicateZonesNodeNotFound",
			request: &proto.CreateVolumeRequest{
				Name: "volume-replicate",
				Parameters: map[string]string{
					"storage":        "zfs",
					"replicate":      "true",
					"replicateZones": "pve-1,pve-99",
				},
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.NotFound, "replicate zone pve-99 not found in cluster cluster-1"),
		},
		{
			msg: "ZoneNotFound",
			request: &proto.CreateVolumeRequest{
				Name:               "pvc-missing-zone",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-99",
							},
						},
					},
				},
			},
			expectedError: status.Error(codes.NotFound, "zone pve-99 not found in cluster cluster-1"),
		},
		{
			msg: "PVCAlreadyExistSameSize",
			request: &proto.CreateVolumeRequest{
				Name:               "pvc-exist-same-size",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
					},
				},
			},
			expected: &proto.CreateVolumeResponse{
				Volume: &proto.Volume{
					VolumeId:      "cluster-1/pve-1/local-lvm/vm-9999-pvc-exist-same-size",
					VolumeContext: volParamDefaults,
					CapacityBytes: csi.MinChunkSizeBytes,
					AccessibleTopology: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
					},
				},
			},
		},
		{
			msg: "CreateVolume",
			request: &proto.CreateVolumeRequest{
				Name:               "pvc-123",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
					},
				},
			},
			expected: &proto.CreateVolumeResponse{
				Volume: &proto.Volume{
					VolumeId:      "cluster-1/pve-1/local-lvm/vm-9999-pvc-123",
					VolumeContext: volParamDefaults,
					CapacityBytes: csi.MinChunkSizeBytes,
					AccessibleTopology: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-1",
							},
						},
					},
				},
			},
		},
		{
			msg: "CreateVolumeMixedCaseZone",
			request: &proto.CreateVolumeRequest{
				Name:               "pvc-mixed",
				Parameters:         volParam,
				VolumeCapabilities: []*proto.VolumeCapability{volcap},
				CapacityRange:      volsize,
				AccessibilityRequirements: &proto.TopologyRequirement{
					Preferred: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-3",
							},
						},
					},
				},
			},
			expected: &proto.CreateVolumeResponse{
				Volume: &proto.Volume{
					VolumeId:      "cluster-1/pve-3/local-lvm/vm-9999-pvc-mixed",
					VolumeContext: volParamDefaults,
					CapacityBytes: csi.MinChunkSizeBytes,
					AccessibleTopology: []*proto.Topology{
						{
							Segments: map[string]string{
								corev1.LabelTopologyRegion: "cluster-1",
								corev1.LabelTopologyZone:   "pve-3",
							},
						},
					},
				},
			},
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.CreateVolume(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(resp, testCase.expected)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(err, testCase.expectedError)
			}
		})
	}
}

// A zone label that differs from the PVE node name only in case must pass the
// replication checks. The single replicate zone is the volume's own node, so
// no replication job is created and the fake API (which has no replication
// endpoint) is enough.
func (ts *configuredTestSuite) TestCreateVolumeReplicationMixedCaseZone() {
	ts.fake.FailRequests("GET /storage/{storage}", fakeapi.WithFaultMessage("Permission check failed"))

	resp, err := ts.s.CreateVolume(ts.T().Context(), &proto.CreateVolumeRequest{
		Name: "volume-replicate-mixed",
		Parameters: map[string]string{
			"storage":        "zfs",
			"replicate":      "true",
			"replicateZones": "PVE-1",
		},
		VolumeCapabilities: []*proto.VolumeCapability{
			{
				AccessMode: &proto.VolumeCapability_AccessMode{
					Mode: proto.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
				AccessType: &proto.VolumeCapability_Mount{
					Mount: &proto.VolumeCapability_MountVolume{
						FsType: "ext4",
					},
				},
			},
		},
		CapacityRange: &proto.CapacityRange{
			RequiredBytes: 1,
			LimitBytes:    100 * 1024 * 1024 * 1024,
		},
		AccessibilityRequirements: &proto.TopologyRequirement{
			Preferred: []*proto.Topology{
				{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "cluster-1",
						corev1.LabelTopologyZone:   "pve-1",
					},
				},
			},
		},
	})
	ts.Require().NoError(err)
	ts.Require().Equal("cluster-1//zfs/vm-10000-volume-replicate-mixed", resp.Volume.VolumeId)
	ts.Require().Equal([]*proto.Topology{
		{
			Segments: map[string]string{
				corev1.LabelTopologyRegion: "cluster-1",
				corev1.LabelTopologyZone:   "PVE-1",
			},
		},
	}, resp.Volume.AccessibleTopology)
}

//nolint:dupl
func (ts *configuredTestSuite) TestDeleteVolume() {
	tests := []struct {
		msg           string
		request       *proto.DeleteVolumeRequest
		expected      *proto.DeleteVolumeResponse
		expectedError error
	}{
		{
			msg: "VolumeID",
			request: &proto.DeleteVolumeRequest{
				VolumeId: "volume-id",
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be in the format of region/zone/storageName/diskName"),
		},
		{
			msg: "WrongCluster",
			request: &proto.DeleteVolumeRequest{
				VolumeId: "fake-region/node/data/volume-id",
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "WrongPVZone",
			request: &proto.DeleteVolumeRequest{
				VolumeId: "cluster-1/pve-removed/local-lvm/vm-9999-pvc-non-exist",
			},
			expected: &proto.DeleteVolumeResponse{},
		},
		{
			msg: "VolumeIDNonExist",
			request: &proto.DeleteVolumeRequest{
				VolumeId: "cluster-1/pve-1/wrong-volume/vm-9999-pvc-non-exist",
			},
			expected: &proto.DeleteVolumeResponse{},
		},
		{
			msg: "PVCNonExist",
			request: &proto.DeleteVolumeRequest{
				VolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-non-exist",
			},
			expected: &proto.DeleteVolumeResponse{},
		},
		{
			msg: "DeleteVolume",
			request: &proto.DeleteVolumeRequest{
				VolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-123",
			},
			expected: &proto.DeleteVolumeResponse{},
		},
		{
			msg: "DeleteVolumeNodeUnreachable",
			request: &proto.DeleteVolumeRequest{
				VolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-error",
			},
			expectedError: status.Error(codes.Internal, "proxmox API error 596: no route to host (596)"),
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			if testCase.msg == "DeleteVolumeNodeUnreachable" {
				ts.fake.FailNode("pve-1", fakeapi.FailureUnreachable)
				defer ts.fake.RecoverNode("pve-1")
			}

			resp, err := ts.s.DeleteVolume(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(resp, testCase.expected)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError, err)
			}
		})
	}
}

func (ts *configuredTestSuite) TestControllerServiceControllerGetCapabilities() {
	resp, err := ts.s.ControllerGetCapabilities(ts.T().Context(), &proto.ControllerGetCapabilitiesRequest{})
	ts.Require().NoError(err)
	ts.Require().NotNil(resp)

	if len(resp.GetCapabilities()) != 9 {
		ts.T().Fatalf("unexpected number of capabilities: %d", len(resp.GetCapabilities()))
	}
}

//nolint:dupl
func (ts *configuredTestSuite) TestControllerPublishVolumeError() {
	volCap := &proto.VolumeCapability{
		AccessMode: &proto.VolumeCapability_AccessMode{
			Mode: proto.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
		AccessType: &proto.VolumeCapability_Mount{
			Mount: &proto.VolumeCapability_MountVolume{
				FsType: "ext4",
			},
		},
	}
	volCtx := map[string]string{
		csi.StorageIDKey: "local-lvm",
	}

	tests := []struct {
		msg           string
		request       *proto.ControllerPublishVolumeRequest
		expected      *proto.ControllerPublishVolumeResponse
		expectedError error
	}{
		{
			msg: "NodeID",
			request: &proto.ControllerPublishVolumeRequest{
				VolumeId:         "volume-id",
				VolumeCapability: volCap,
				VolumeContext:    volCtx,
			},
			expectedError: status.Error(codes.InvalidArgument, "NodeID must be in format <nodeName>/<vmID> or <nodeName>"),
		},
		{
			msg: "VolumeCapability",
			request: &proto.ControllerPublishVolumeRequest{
				NodeId:        "node-id",
				VolumeId:      "volume-id",
				VolumeContext: volCtx,
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeCapability must be provided"),
		},
		{
			msg: "WrongVolumeID",
			request: &proto.ControllerPublishVolumeRequest{
				NodeId:           "node-id",
				VolumeId:         "volume-id",
				VolumeCapability: volCap,
				VolumeContext:    volCtx,
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be in the format of region/zone/storageName/diskName"),
		},
		{
			msg: "WrongCluster",
			request: &proto.ControllerPublishVolumeRequest{
				NodeId:           "node-id",
				VolumeId:         "fake-region/node-id/data/volume-id",
				VolumeCapability: volCap,
				VolumeContext:    volCtx,
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "VolumeNotExist",
			request: &proto.ControllerPublishVolumeRequest{
				NodeId:           "cluster-1-node-1",
				VolumeId:         "cluster-1/pve-1/local-lvm/vm-9999-pvc-123-not-exist",
				VolumeCapability: volCap,
				VolumeContext:    volCtx,
			},
			expectedError: status.Error(codes.NotFound, "volume cluster-1/pve-1/local-lvm/vm-9999-pvc-123-not-exist not found"),
		},
		{
			msg: "VolumeAlreadyAttached",
			request: &proto.ControllerPublishVolumeRequest{
				NodeId:           "cluster-1-node-1",
				VolumeId:         "cluster-1/pve-1/local-lvm/vm-9999-pvc-123",
				VolumeCapability: volCap,
				VolumeContext:    volCtx,
			},
			expected: &proto.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{
					"DevicePath": "/dev/disk/by-id/wwn-0x5056432d49443031",
					"lun":        "1",
				},
			},
		},
		{
			msg: "VolumeAlreadyAttachedUppercaseNode",
			request: &proto.ControllerPublishVolumeRequest{
				NodeId:           "cluster-1-node-3",
				VolumeId:         "cluster-1/Pve-3/local-lvm/vm-9999-pvc-node3",
				VolumeCapability: volCap,
				VolumeContext:    volCtx,
			},
			expected: &proto.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{
					"DevicePath": "/dev/disk/by-id/wwn-0x5056432d49443031",
					"lun":        "1",
				},
			},
		},
		{
			msg: "VolumeAlreadyAttachedMixedCaseZone",
			request: &proto.ControllerPublishVolumeRequest{
				NodeId:           "cluster-1-node-3",
				VolumeId:         "cluster-1/pve-3/local-lvm/vm-9999-pvc-node3",
				VolumeCapability: volCap,
				VolumeContext:    volCtx,
			},
			expected: &proto.ControllerPublishVolumeResponse{
				PublishContext: map[string]string{
					"DevicePath": "/dev/disk/by-id/wwn-0x5056432d49443031",
					"lun":        "1",
				},
			},
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.ControllerPublishVolume(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(resp, testCase.expected)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError, err)
			}
		})
	}
}

func (ts *configuredTestSuite) TestControllerPublishVolumeAttributesClass() {
	volCap := &proto.VolumeCapability{
		AccessMode: &proto.VolumeCapability_AccessMode{
			Mode: proto.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
		AccessType: &proto.VolumeCapability_Mount{
			Mount: &proto.VolumeCapability_MountVolume{
				FsType: "ext4",
			},
		},
	}

	create := func(name string) *proto.CreateVolumeResponse {
		resp, err := ts.s.CreateVolume(ts.T().Context(), &proto.CreateVolumeRequest{
			Name:               name,
			Parameters:         map[string]string{csi.StorageIDKey: "local-lvm"},
			MutableParameters:  map[string]string{csi.StorageDiskIOPSKey: "100"},
			VolumeCapabilities: []*proto.VolumeCapability{volCap},
			CapacityRange:      &proto.CapacityRange{RequiredBytes: 1},
			AccessibilityRequirements: &proto.TopologyRequirement{
				Preferred: []*proto.Topology{
					{
						Segments: map[string]string{
							corev1.LabelTopologyRegion: "cluster-1",
							corev1.LabelTopologyZone:   "pve-1",
						},
					},
				},
			},
		})
		ts.Require().NoError(err)

		return resp
	}

	// Both volumes are created with a 100 IOPS class. The PV of the second one
	// now refers to a class without limits, the first limit must not survive.
	created := create("pvc-iops")
	switched := create("pvc-iops-switched")

	tests := []struct {
		msg            string
		volumeID       string
		volumeContext  map[string]string
		expectedBackup bool
		expectedIOPS   *int
	}{
		{
			msg:            "VolumeAttributesClassAtCreate",
			volumeID:       created.GetVolume().GetVolumeId(),
			volumeContext:  created.GetVolume().GetVolumeContext(),
			expectedBackup: false,
			expectedIOPS:   new(100),
		},
		{
			msg:            "VolumeAttributesClassAfterCreate",
			volumeID:       "cluster-1/pve-1/local-lvm/vm-9999-pvc-vac",
			volumeContext:  map[string]string{csi.StorageIDKey: "local-lvm", "backup": "1"},
			expectedBackup: false,
		},
		{
			msg:            "VolumeAttributesClassChangedAfterCreate",
			volumeID:       switched.GetVolume().GetVolumeId(),
			volumeContext:  switched.GetVolume().GetVolumeContext(),
			expectedBackup: false,
		},
		{
			msg:            "VolumeAttributesClassNotFound",
			volumeID:       "cluster-1/pve-1/local-lvm/vm-9999-pvc-vac-missing",
			volumeContext:  map[string]string{csi.StorageIDKey: "local-lvm", "backup": "1"},
			expectedBackup: true,
		},
		{
			msg:            "NoVolumeAttributesClass",
			volumeID:       "cluster-1/pve-1/local-lvm/vm-9999-pvc-novac",
			volumeContext:  map[string]string{csi.StorageIDKey: "local-lvm", "backup": "1"},
			expectedBackup: true,
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.ControllerPublishVolume(ts.T().Context(), &proto.ControllerPublishVolumeRequest{
				NodeId:           "cluster-1-node-1",
				VolumeId:         testCase.volumeID,
				VolumeCapability: volCap,
				VolumeContext:    testCase.volumeContext,
			})
			ts.Require().NoError(err)

			lun, err := strconv.Atoi(resp.GetPublishContext()["lun"])
			ts.Require().NoError(err)

			drive := ts.currentConfig().SCSI[lun]
			ts.Require().NotNil(drive.Backup)
			ts.Require().Equal(testCase.expectedBackup, *drive.Backup)
			ts.Require().Equal(testCase.expectedIOPS, drive.IOPSRD)
			ts.Require().Equal(testCase.expectedIOPS, drive.IOPSWR)
		})
	}
}

//nolint:dupl
func (ts *configuredTestSuite) TestControllerUnpublishVolumeError() {
	tests := []struct {
		msg           string
		request       *proto.ControllerUnpublishVolumeRequest
		expectedError error
	}{
		{
			msg: "NodeID",
			request: &proto.ControllerUnpublishVolumeRequest{
				VolumeId: "volume-id",
			},
			expectedError: status.Error(codes.InvalidArgument, "NodeID must be in format <nodeName>/<vmID> or <nodeName>"),
		},
		{
			msg: "WrongVolumeID",
			request: &proto.ControllerUnpublishVolumeRequest{
				NodeId:   "node-id",
				VolumeId: "volume-id",
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be in the format of region/zone/storageName/diskName"),
		},
		{
			msg: "WrongCluster",
			request: &proto.ControllerUnpublishVolumeRequest{
				NodeId:   "node-id",
				VolumeId: "fake-region/node/data/volume-id",
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "WrongPVZone",
			request: &proto.ControllerUnpublishVolumeRequest{
				NodeId:   "cluster-1-node-2",
				VolumeId: "cluster-1/pve-removed/local-lvm/vm-9999-pvc-exist",
			},
		},
		{
			msg: "AlreadyDetached",
			request: &proto.ControllerUnpublishVolumeRequest{
				NodeId:   "cluster-1-node-2",
				VolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-123",
			},
		},
		{
			msg: "DetachVolumeUppercaseNode",
			request: &proto.ControllerUnpublishVolumeRequest{
				NodeId:   "cluster-1-node-3",
				VolumeId: "cluster-1/Pve-3/local-lvm/vm-9999-pvc-node3-detached",
			},
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			_, err := ts.s.ControllerUnpublishVolume(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError.Error(), err.Error())
			}
		})
	}
}

func (ts *configuredTestSuite) TestValidateVolumeCapabilities() {
	_, err := ts.s.ValidateVolumeCapabilities(ts.T().Context(), &proto.ValidateVolumeCapabilitiesRequest{})
	ts.Require().Error(err)
	ts.Require().Equal(status.Error(codes.Unimplemented, ""), err)
}

func (ts *configuredTestSuite) TestListVolumes() {
	_, err := ts.s.ListVolumes(ts.T().Context(), &proto.ListVolumesRequest{})
	ts.Require().Error(err)
	ts.Require().Equal(status.Error(codes.Unimplemented, ""), err)
}

func (ts *configuredTestSuite) TestGetCapacity() {
	tests := []struct {
		msg           string
		request       *proto.GetCapacityRequest
		expected      *proto.GetCapacityResponse
		expectedError error
	}{
		{
			msg:           "NoTopology",
			request:       &proto.GetCapacityRequest{},
			expectedError: status.Error(codes.InvalidArgument, "no topology specified"),
		},
		{
			msg: "NoTopology",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{},
			},
			expectedError: status.Error(codes.InvalidArgument, "region and storage must be provided"),
		},
		{
			msg: "TopologyRegion",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "region",
					},
				},
				Parameters: map[string]string{
					csi.StorageIDKey: "local-lvm",
				},
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "TopologyZone",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyZone: "zone",
					},
				},
				Parameters: map[string]string{
					csi.StorageIDKey: "local-lvm",
				},
			},
			expectedError: status.Error(codes.InvalidArgument, "region and storage must be provided"),
		},
		{
			msg: "TopologyStorageName",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "region",
						corev1.LabelTopologyZone:   "zone",
					},
				},
			},
			expectedError: status.Error(codes.InvalidArgument, "region and storage must be provided"),
		},
		{
			msg: "Topology",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "region",
						corev1.LabelTopologyZone:   "zone",
					},
				},
				Parameters: map[string]string{
					csi.StorageIDKey: "local-lvm",
				},
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "StorageNotExists",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "cluster-1",
						corev1.LabelTopologyZone:   "pve-1",
					},
				},
				Parameters: map[string]string{
					csi.StorageIDKey: "storage",
				},
			},
			expectedError: status.Error(codes.Internal, "not found"),
		},
		{
			msg: "Storage",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "cluster-1",
						corev1.LabelTopologyZone:   "pve-1",
					},
				},
				Parameters: map[string]string{
					csi.StorageIDKey: "local-lvm",
				},
			},
			expected: &proto.GetCapacityResponse{
				AvailableCapacity: 50 * 1024 * 1024 * 1024,
			},
		},
		{
			msg: "StorageMixedCaseZone",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "cluster-1",
						corev1.LabelTopologyZone:   "pve-3",
					},
				},
				Parameters: map[string]string{
					csi.StorageIDKey: "local-lvm",
				},
			},
			expected: &proto.GetCapacityResponse{
				AvailableCapacity: 50 * 1024 * 1024 * 1024,
			},
		},
		{
			msg: "StorageZoneNotFound",
			request: &proto.GetCapacityRequest{
				AccessibleTopology: &proto.Topology{
					Segments: map[string]string{
						corev1.LabelTopologyRegion: "cluster-1",
						corev1.LabelTopologyZone:   "pve-99",
					},
				},
				Parameters: map[string]string{
					csi.StorageIDKey: "local-lvm",
				},
			},
			expectedError: status.Error(codes.NotFound, "zone pve-99 not found in cluster cluster-1"),
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.GetCapacity(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(testCase.expected, resp)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError, err)
			}
		})
	}
}

func (ts *configuredTestSuite) TestCreateSnapshot() {
	// Proxmox VE refuses GET /storage/{storage} to a token without Datastore.Allocate.
	ts.fake.FailRequests("GET /storage/{storage}", fakeapi.WithFaultMessage("Permission check failed"))

	tests := []struct {
		msg           string
		request       *proto.CreateSnapshotRequest
		expected      *proto.CreateSnapshotResponse
		expectedError error
	}{
		{
			msg:           "VolumeID",
			request:       &proto.CreateSnapshotRequest{},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be in the format of region/zone/storageName/diskName"),
		},
		{
			msg: "WrongCluster",
			request: &proto.CreateSnapshotRequest{
				Name: "name",
				Parameters: map[string]string{
					"param": "value",
				},
				SourceVolumeId: "fake-region/node/data/volume-id",
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "StorageRBD",
			request: &proto.CreateSnapshotRequest{
				Name:           "snap",
				SourceVolumeId: "cluster-1/pve-1/ceph/vm-9999-pvc-ceph-source",
			},
			expectedError: status.Error(codes.Internal, "storage type rbd(ceph) does not support snapshot"),
		},
		{
			msg: "UnknownZoneParam",
			request: &proto.CreateSnapshotRequest{
				Name:           "snap",
				SourceVolumeId: "cluster-1/pve-3/local-lvm/vm-9999-pvc-node3",
				Parameters:     map[string]string{"zone": "pve-99"},
			},
			expectedError: status.Error(codes.NotFound, "zone pve-99 not found in cluster cluster-1"),
		},
		{
			msg: "ZoneParamWithoutStorage",
			request: &proto.CreateSnapshotRequest{
				Name:           "snap",
				SourceVolumeId: "cluster-1/pve-3/local-lvm/vm-9999-pvc-node3",
				Parameters:     map[string]string{"zone": "pve-2"},
			},
			expectedError: status.Error(codes.InvalidArgument, "zone specified in parameters is not valid for the storage"),
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.CreateSnapshot(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(testCase.expected, resp)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError, err)
			}
		})
	}
}

// A snapshot copied to another zone from a volume whose topology label differs
// from the node name only in case must be created on the target node, not on
// the source node, and keep the target zone label in the snapshot ID.
func (ts *configuredTestSuite) TestCreateSnapshotCrossZoneMixedCaseVolume() {
	ts.fake.FailRequests("GET /storage/{storage}", fakeapi.WithFaultMessage("Permission check failed"))

	tests := []struct {
		msg        string
		name       string
		zone       string
		expectedID string
	}{
		{
			msg:        "ExactCaseTargetZone",
			name:       "snap-cross",
			zone:       "pve-1",
			expectedID: "cluster-1/pve-1/local-lvm/vm-9999-snap-cross",
		},
		{
			msg:        "MixedCaseTargetZone",
			name:       "snap-mixed",
			zone:       "PVE-1",
			expectedID: "cluster-1/PVE-1/local-lvm/vm-9999-snap-mixed",
		},
	}

	for _, testCase := range tests {
		ts.Run(testCase.msg, func() {
			resp, err := ts.s.CreateSnapshot(ts.T().Context(), &proto.CreateSnapshotRequest{
				Name:           testCase.name,
				SourceVolumeId: "cluster-1/pve-3/local-lvm/vm-9999-pvc-node3",
				Parameters:     map[string]string{"zone": testCase.zone},
			})
			ts.Require().NoError(err)
			ts.Require().Equal(testCase.expectedID, resp.GetSnapshot().GetSnapshotId())
			ts.Require().Equal("cluster-1/pve-3/local-lvm/vm-9999-pvc-node3", resp.GetSnapshot().GetSourceVolumeId())
			ts.Require().True(resp.GetSnapshot().GetReadyToUse())
			ts.Require().Equal(csi.MinChunkSizeBytes, resp.GetSnapshot().GetSizeBytes())

			volID := "local-lvm:vm-9999-" + testCase.name
			ts.Require().True(ts.storageHasVolume("pve-1", "local-lvm", volID), "snapshot volume must exist on the target node pve-1")
			ts.Require().False(ts.storageHasVolume("Pve-3", "local-lvm", volID), "snapshot volume must not be copied on the source node Pve-3")
		})
	}
}

func (ts *configuredTestSuite) TestDeleteSnapshot() {
	tests := []struct {
		msg           string
		request       *proto.DeleteSnapshotRequest
		expected      *proto.DeleteSnapshotResponse
		expectedError error
	}{
		{
			msg:           "VolumeID",
			request:       &proto.DeleteSnapshotRequest{},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be in the format of region/zone/storageName/diskName"),
		},
		{
			msg: "WrongCluster",
			request: &proto.DeleteSnapshotRequest{
				SnapshotId: "fake-region/node/data/volume-id",
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "PVCNonExist",
			request: &proto.DeleteSnapshotRequest{
				SnapshotId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-none",
			},
			expected: &proto.DeleteSnapshotResponse{},
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.DeleteSnapshot(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(testCase.expected, resp)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError, err)
			}
		})
	}
}

func (ts *configuredTestSuite) TestListSnapshots() {
	_, err := ts.s.ListSnapshots(ts.T().Context(), &proto.ListSnapshotsRequest{})
	ts.Require().Error(err)
	ts.Require().Equal(status.Error(codes.Unimplemented, ""), err)
}

func (ts *configuredTestSuite) TestControllerExpandVolumeError() {
	capRange := &proto.CapacityRange{
		RequiredBytes: 100 * csi.GiB,
		LimitBytes:    150 * csi.GiB,
	}

	tests := []struct {
		msg           string
		request       *proto.ControllerExpandVolumeRequest
		expected      *proto.ControllerExpandVolumeResponse
		expectedError error
	}{
		{
			msg: "VolumeID",
			request: &proto.ControllerExpandVolumeRequest{
				CapacityRange: capRange,
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be in the format of region/zone/storageName/diskName"),
		},
		{
			msg: "CapacityRange",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId: "volume-id",
			},
			expectedError: status.Error(codes.InvalidArgument, "CapacityRange must be provided"),
		},
		{
			msg: "CapacityRangeLimit",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId: "volume-id",
				CapacityRange: &proto.CapacityRange{
					RequiredBytes: 150 * csi.GiB,
					LimitBytes:    100 * csi.GiB,
				},
			},
			expectedError: status.Error(codes.OutOfRange, "after round-up, volume size exceeds the limit specified"),
		},
		{
			msg: "WrongCluster",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId:      "fake-region/node/data/volume-id",
				CapacityRange: capRange,
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "WrongPVC",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId:      "cluster-1/pve-1/local-lvm/vm-9999-pvc-none",
				CapacityRange: capRange,
			},
			expectedError: status.Error(codes.NotFound, "volume cluster-1/pve-1/local-lvm/vm-9999-pvc-none not found"),
		},
		{
			msg: "WrongPVZone",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId:      "cluster-1/pve-removed/local-lvm/vm-9999-pvc-exist",
				CapacityRange: capRange,
			},
			expectedError: status.Error(codes.NotFound, "zone pve-removed not found in cluster cluster-1"),
		},
		{
			msg: "UnpublishedVolume",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId:      "cluster-1/pve-1/local-lvm/vm-9999-pvc-unpublished",
				CapacityRange: capRange,
			},
			expectedError: status.Error(codes.Internal, "cannot resize unpublished"),
		},
		{
			msg: "ExpandVolume",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId:      "cluster-1/pve-1/local-lvm/vm-9999-pvc-123",
				CapacityRange: capRange,
			},
			expected: &proto.ControllerExpandVolumeResponse{
				CapacityBytes:         100 * csi.GiB,
				NodeExpansionRequired: true,
			},
		},
		{
			msg: "ExpandVolumeSharedStorageVMOnDifferentNode",
			request: &proto.ControllerExpandVolumeRequest{
				VolumeId:      "cluster-1//rbd/9999/vm-9999-volume-rbd.raw",
				CapacityRange: capRange,
			},
			expected: &proto.ControllerExpandVolumeResponse{
				CapacityBytes:         100 * csi.GiB,
				NodeExpansionRequired: true,
			},
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.ControllerExpandVolume(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(testCase.expected, resp)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError, err)
			}
		})
	}
}

func (ts *configuredTestSuite) TestControllerGetVolume() {
	_, err := ts.s.ControllerGetVolume(ts.T().Context(), &proto.ControllerGetVolumeRequest{})
	ts.Require().Error(err)
	ts.Require().Equal(status.Error(codes.Unimplemented, ""), err)
}

//nolint:dupl
func (ts *configuredTestSuite) TestControllerModifyVolume() {
	tests := []struct {
		msg           string
		request       *proto.ControllerModifyVolumeRequest
		expected      *proto.ControllerModifyVolumeResponse
		expectedError error
	}{
		{
			msg:           "VolumeID",
			request:       &proto.ControllerModifyVolumeRequest{},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be provided"),
		},
		{
			msg: "MutableParameters",
			request: &proto.ControllerModifyVolumeRequest{
				VolumeId: "volume-id",
				MutableParameters: map[string]string{
					"diskIOPS": "abc",
				},
			},
			expectedError: status.Error(codes.InvalidArgument, "parameters diskIOPS must be a number"),
		},
		{
			msg: "WrongVolumeID",
			request: &proto.ControllerModifyVolumeRequest{
				VolumeId: "volume-id",
			},
			expectedError: status.Error(codes.InvalidArgument, "VolumeID must be in the format of region/zone/storageName/diskName"),
		},
		{
			msg: "WrongCluster",
			request: &proto.ControllerModifyVolumeRequest{
				VolumeId: "fake-region/node/data/volume-id",
			},
			expectedError: status.Error(codes.Internal, "cluster not found"),
		},
		{
			msg: "WrongPVZone",
			request: &proto.ControllerModifyVolumeRequest{
				VolumeId: "cluster-1/pve-removed/local-lvm/vm-9999-pvc-exist",
			},
			expectedError: status.Error(codes.NotFound, "zone pve-removed not found in cluster cluster-1"),
		},
		{
			msg: "VolumeNotExist",
			request: &proto.ControllerModifyVolumeRequest{
				VolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-123-not-exist",
			},
			expectedError: status.Error(codes.NotFound, "volume cluster-1/pve-1/local-lvm/vm-9999-pvc-123-not-exist not found"),
		},
		{
			msg: "UnpublishedVolume",
			request: &proto.ControllerModifyVolumeRequest{
				VolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-unpublished",
			},
			expectedError: status.Error(codes.NotFound, "volume is not published"),
		},
		{
			msg: "ModifyVolume",
			request: &proto.ControllerModifyVolumeRequest{
				VolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-123",
				MutableParameters: map[string]string{
					"diskIOPS": "100",
				},
			},
			expected: &proto.ControllerModifyVolumeResponse{},
		},
	}

	for _, testCase := range tests {
		ts.Run(fmt.Sprint(testCase.msg), func() {
			resp, err := ts.s.ControllerModifyVolume(ts.T().Context(), testCase.request)
			if testCase.expectedError == nil {
				ts.Require().NoError(err)
				ts.Require().Equal(testCase.expected, resp)
			} else {
				ts.Require().Error(err)
				ts.Require().Equal(testCase.expectedError, err)
			}
		})
	}
}
