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
	"context"
	"time"

	proto "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/storage"

	corev1 "k8s.io/api/core/v1"
)

const (
	taskStatusRoute = "GET /nodes/{node}/tasks/{upid}/status"
	copyRoute       = "POST /nodes/{node}/storage/{storage}/content/{volume...}"
)

// setupCopyCluster points cluster-1 at a fake with one LVM-thin storage holding source, whose tasks run until the
// test ends them.
func (ts *configuredTestSuite) setupCopyCluster(source string) {
	ts.fake = fakeapi.NewCluster(ts.T(), fakeapi.WithNodes("pve-1"), fakeapi.WithManualTasks())
	ts.fake.Node("pve-1").AddStorage("local-lvm", "lvmthin",
		fakeapi.WithCapacity(100<<30, 50<<30, 50<<30),
		fakeapi.WithVolume(storage.Volume{VolID: "local-lvm:" + source, Format: "raw", Size: 1 << 30, VMID: 9999}))

	ts.s.ProxmoxPool().Set("cluster-1", ts.fake.Client(ts.T()))
}

// startCopy calls create while the copy's status can't be read, so its wait ends with the copy still running, as
// it does when the sidecar's timeout ends the request. It returns the copy task.
func (ts *configuredTestSuite) startCopy(create func() error) string {
	ts.fake.FailRequests(taskStatusRoute)
	defer ts.fake.ClearFaults()

	ts.Equal(codes.Unavailable, status.Code(create()), "a request that ends while the copy runs is not final")

	running := ts.fake.Tasks().Running()
	ts.Require().Len(running, 1)

	return running[0]
}

func (ts *configuredTestSuite) createCopySnapshot(ctx context.Context) (*proto.CreateSnapshotResponse, error) {
	return ts.s.CreateSnapshot(ctx, &proto.CreateSnapshotRequest{
		Name:           "snapshot-copy",
		SourceVolumeId: "cluster-1/pve-1/local-lvm/vm-9999-pvc-source",
	})
}

func (ts *configuredTestSuite) startCopySnapshot() string {
	return ts.startCopy(func() error {
		_, err := ts.createCopySnapshot(ts.T().Context())

		return err
	})
}

func (ts *configuredTestSuite) TestCreateSnapshotCopyRunning() {
	ts.setupCopyCluster("vm-9999-pvc-source")
	upid := ts.startCopySnapshot()

	resp, err := ts.createCopySnapshot(ts.T().Context())
	ts.Require().Nil(resp, "the retry reported the target of a running copy")
	ts.Require().Equal(status.Error(codes.Unavailable, "volume cluster-1/pve-1/local-lvm/vm-9999-snapshot-copy is not yet available"), err)

	ts.fake.Tasks().Complete(upid)

	resp, err = ts.createCopySnapshot(ts.T().Context())
	ts.Require().NoError(err)
	ts.Require().True(resp.GetSnapshot().GetReadyToUse())
	ts.Require().Equal(int64(1<<30), resp.GetSnapshot().GetSizeBytes())
}

func (ts *configuredTestSuite) TestCreateVolumeCopyRunning() {
	ts.setupCopyCluster("vm-9999-snapshot-source")

	createVolume := func() (*proto.CreateVolumeResponse, error) {
		return ts.s.CreateVolume(ts.T().Context(), &proto.CreateVolumeRequest{
			Name:       "pvc-restore",
			Parameters: map[string]string{"storage": "local-lvm"},
			VolumeCapabilities: []*proto.VolumeCapability{
				{
					AccessMode: &proto.VolumeCapability_AccessMode{
						Mode: proto.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
					AccessType: &proto.VolumeCapability_Mount{
						Mount: &proto.VolumeCapability_MountVolume{FsType: "ext4"},
					},
				},
			},
			CapacityRange:       &proto.CapacityRange{RequiredBytes: 1 << 30},
			VolumeContentSource: contentSource("cluster-1/pve-1/local-lvm/vm-9999-snapshot-source", true),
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
	}

	upid := ts.startCopy(func() error {
		_, err := createVolume()

		return err
	})

	resp, err := createVolume()
	ts.Require().Nil(resp, "the retry returned the target of a running copy")
	ts.Require().Equal(status.Error(codes.Unavailable, "volume cluster-1/pve-1/local-lvm/vm-9999-pvc-restore is not yet available"), err)

	ts.fake.Tasks().Complete(upid)

	resp, err = createVolume()
	ts.Require().NoError(err)
	ts.Require().Equal("cluster-1/pve-1/local-lvm/vm-9999-pvc-restore", resp.GetVolume().GetVolumeId())
}

func (ts *configuredTestSuite) TestCreateSnapshotCopyFailedLeavesTarget() {
	ts.setupCopyCluster("vm-9999-pvc-source")
	ts.fake.FailRequests(copyRoute, fakeapi.AsFailedTask())

	upid := ts.startCopySnapshot()

	ts.fake.Tasks().Complete(upid)

	for range 2 {
		resp, err := ts.createCopySnapshot(ts.T().Context())
		ts.Require().Nil(resp, "a retry reported the target of a failed copy")
		ts.Require().Equal(status.Error(codes.Internal, "failed to copy disk to cluster-1/pve-1/local-lvm/vm-9999-snapshot-copy, exit status: fakeapi: injected fault"), err)
	}

	ts.Require().Empty(ts.fake.Tasks().Running(), "a retry started another copy")
	ts.Require().True(ts.storageHasVolume("pve-1", "local-lvm", "local-lvm:vm-9999-snapshot-copy"), "the driver deleted a target it cannot know it created")
}

func (ts *configuredTestSuite) TestCreateSnapshotCopyFailed() {
	ts.setupCopyCluster("vm-9999-pvc-source")
	upid := ts.startCopySnapshot()

	ts.fake.Tasks().Fail(upid, "command 'dd' failed: exit code 1")

	// A retry that started a new copy would wait for it, so the context ends that wait.
	ctx, cancel := context.WithTimeout(ts.T().Context(), 5*time.Second)
	defer cancel()

	resp, err := ts.createCopySnapshot(ctx)
	ts.Require().Nil(resp)
	ts.Require().Equal(status.Error(codes.Internal, "failed to copy disk to cluster-1/pve-1/local-lvm/vm-9999-snapshot-copy, exit status: command 'dd' failed: exit code 1"), err)

	ts.Require().NotEqual(upid, ts.startCopySnapshot(), "the next retry starts a new copy")
}
