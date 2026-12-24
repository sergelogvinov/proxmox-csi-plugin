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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	proto "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sergelogvinov/go-proxmox-rest/fakeapi"
	"github.com/sergelogvinov/go-proxmox-rest/nodes/storage"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/csi"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/kubernetes/copytask"
	volume "github.com/sergelogvinov/proxmox-csi-plugin/pkg/utils/volume"
	testcluster "github.com/sergelogvinov/proxmox-csi-plugin/test/cluster"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	// copyTestSource is a 5Gi volume on pve-1's local-lvm.
	copyTestSource     = "cluster-1/pve-1/local-lvm/vm-9999-pvc-exist"
	copyTestSourceSize = int64(5 << 30)
	copyTestSnapshot   = "cluster-1/pve-1/local-lvm/vm-9999-snap-copy"
	copyTestRestored   = "cluster-1/pve-1/local-lvm/vm-9999-pvc-restore"

	copyRoute = "POST /nodes/{node}/storage/{storage}/content/{volume...}"
)

// requestTimeout stands in for a sidecar's --timeout that a copy outlasts.
func requestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 300*time.Millisecond)
}

func copySnapshotRequest() *proto.CreateSnapshotRequest {
	return &proto.CreateSnapshotRequest{
		Name:           "snap-copy",
		SourceVolumeId: copyTestSource,
	}
}

func copyRestoreRequest() *proto.CreateVolumeRequest {
	return &proto.CreateVolumeRequest{
		Name: "pvc-restore",
		VolumeCapabilities: []*proto.VolumeCapability{{
			AccessMode: &proto.VolumeCapability_AccessMode{Mode: proto.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
			AccessType: &proto.VolumeCapability_Mount{Mount: &proto.VolumeCapability_MountVolume{FsType: "ext4"}},
		}},
		Parameters:    map[string]string{"storage": "local-lvm"},
		CapacityRange: &proto.CapacityRange{RequiredBytes: copyTestSourceSize},
		AccessibilityRequirements: &proto.TopologyRequirement{
			Preferred: []*proto.Topology{{
				Segments: map[string]string{
					corev1.LabelTopologyRegion: "cluster-1",
					corev1.LabelTopologyZone:   "pve-1",
				},
			}},
		},
		VolumeContentSource: contentSource(copyTestSource, true),
	}
}

// useManualTasks restarts the fake cluster so that tasks, copies included,
// run until the test completes or fails them.
func (ts *configuredTestSuite) useManualTasks() {
	ts.fake = testcluster.SetupFakeCluster(ts.T(), ts.s.ProxmoxPool(), fakeapi.WithManualTasks())
}

// runningCopies returns the UPIDs of the disk copies still running.
func (ts *configuredTestSuite) runningCopies() []string {
	return slices.DeleteFunc(ts.fake.Tasks().Running(), func(upid string) bool {
		return !strings.Contains(upid, ":imgcopy:")
	})
}

// copyRecords returns the names of the Leases recording disk copies.
func (ts *configuredTestSuite) copyRecords() []string {
	leases, err := ts.kclient.CoordinationV1().Leases(testcluster.ControllerNamespace).List(ts.T().Context(), metav1.ListOptions{
		LabelSelector: copytask.Label + "=true",
	})
	ts.Require().NoError(err)

	names := make([]string, 0, len(leases.Items))
	for _, l := range leases.Items {
		names = append(names, l.Name)
	}

	return names
}

// snapshotListed reports whether pve-1's local-lvm lists the snapshot.
func (ts *configuredTestSuite) snapshotListed() bool {
	vols, err := ts.fake.Client(ts.T()).Nodes("pve-1").Storage().Content("local-lvm").List(ts.T().Context(), nil)
	ts.Require().NoError(err)

	return slices.ContainsFunc(vols, func(v storage.Volume) bool { return v.VolID == "local-lvm:vm-9999-snap-copy" })
}

// requireCode asserts that err is a gRPC status error with code.
func (ts *configuredTestSuite) requireCode(err error, code codes.Code) {
	ts.T().Helper()

	ts.Require().Error(err)
	ts.Require().Equal(code, status.Code(err), "unexpected error: %v", err)
}

// startSnapshotCopy issues a snapshot request that outlasts its timeout and
// returns the UPID of the copy it started.
func (ts *configuredTestSuite) startSnapshotCopy(s *csi.ControllerService) string {
	ctx, cancel := requestTimeout(ts.T().Context())
	defer cancel()

	_, err := s.CreateSnapshot(ctx, copySnapshotRequest())
	ts.requireCode(err, codes.Unavailable)

	copies := ts.runningCopies()
	ts.Require().Len(copies, 1)
	ts.Require().Len(ts.copyRecords(), 1)

	return copies[0]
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

// A snapshot request retried while its copy runs must not report the
// listed target as a ready snapshot, nor start a second copy.
func (ts *configuredTestSuite) TestCreateSnapshotCopyRunning() {
	ts.useManualTasks()

	upid := ts.startSnapshotCopy(ts.s)
	ts.Require().True(ts.snapshotListed(), "proxmox lists a copy's target while the copy runs")

	ctx, cancel := requestTimeout(ts.T().Context())
	defer cancel()

	_, err := ts.s.CreateSnapshot(ctx, copySnapshotRequest())
	ts.requireCode(err, codes.Unavailable)
	ts.Require().Equal([]string{upid}, ts.runningCopies(), "a retry must not start another copy")

	ts.fake.Tasks().Complete(upid)

	resp, err := ts.s.CreateSnapshot(ts.T().Context(), copySnapshotRequest())
	ts.Require().NoError(err)
	ts.Require().Equal(copyTestSnapshot, resp.GetSnapshot().GetSnapshotId())
	ts.Require().True(resp.GetSnapshot().GetReadyToUse())
	ts.Require().Equal(copyTestSourceSize, resp.GetSnapshot().GetSizeBytes())
	ts.Require().Empty(ts.copyRecords(), "a finished copy leaves no record")
}

// The copy record outlives the controller: a controller started while the
// copy runs, as after a restart or a leader change, still waits for it.
func (ts *configuredTestSuite) TestCreateSnapshotCopyRunningAfterRestart() {
	ts.useManualTasks()

	upid := ts.startSnapshotCopy(ts.s)

	restarted, err := csi.NewControllerService(ts.kclient, ts.configCase.config)
	ts.Require().NoError(err)
	restarted.ProxmoxPool().Set("cluster-1", ts.fake.Client(ts.T()))

	ctx, cancel := requestTimeout(ts.T().Context())
	defer cancel()

	_, err = restarted.CreateSnapshot(ctx, copySnapshotRequest())
	ts.requireCode(err, codes.Unavailable)

	ts.fake.Tasks().Complete(upid)

	resp, err := restarted.CreateSnapshot(ts.T().Context(), copySnapshotRequest())
	ts.Require().NoError(err)
	ts.Require().True(resp.GetSnapshot().GetReadyToUse())
	ts.Require().Empty(ts.copyRecords())
}

// A copy that fails after its request ended is reported by the retry, and
// the next retry copies again.
func (ts *configuredTestSuite) TestCreateSnapshotCopyFailed() {
	ts.useManualTasks()

	upid := ts.startSnapshotCopy(ts.s)
	ts.fake.Tasks().Fail(upid, "copy failed")

	_, err := ts.s.CreateSnapshot(ts.T().Context(), copySnapshotRequest())
	ts.requireCode(err, codes.Internal)
	ts.Require().Contains(err.Error(), "copy failed")
	ts.Require().Empty(ts.copyRecords())
	ts.Require().False(ts.snapshotListed())

	retry := ts.startSnapshotCopy(ts.s)
	ts.Require().NotEqual(upid, retry, "the retry starts a new copy")
}

// A failed copy that leaves its target listed must not have that target
// reported as a snapshot: the target is removed.
func (ts *configuredTestSuite) TestCreateSnapshotCopyFailedLeavesTarget() {
	ts.fake.FailRequests(copyRoute, fakeapi.AsFailedTask())

	_, err := ts.s.CreateSnapshot(ts.T().Context(), copySnapshotRequest())
	ts.requireCode(err, codes.Internal)
	ts.Require().False(ts.snapshotListed(), "a failed copy's target is removed")
	ts.Require().Empty(ts.copyRecords())

	ts.fake.ClearFaults()

	resp, err := ts.s.CreateSnapshot(ts.T().Context(), copySnapshotRequest())
	ts.Require().NoError(err)
	ts.Require().True(resp.GetSnapshot().GetReadyToUse())
}

// A restore retried while its copy runs must not return the listed target
// as the restored volume.
func (ts *configuredTestSuite) TestCreateVolumeFromSnapshotCopyRunning() {
	ts.useManualTasks()

	ctx, cancel := requestTimeout(ts.T().Context())
	defer cancel()

	_, err := ts.s.CreateVolume(ctx, copyRestoreRequest())
	ts.requireCode(err, codes.Unavailable)

	copies := ts.runningCopies()
	ts.Require().Len(copies, 1)
	ts.Require().Len(ts.copyRecords(), 1)

	ctx, cancel = requestTimeout(ts.T().Context())
	defer cancel()

	_, err = ts.s.CreateVolume(ctx, copyRestoreRequest())
	ts.requireCode(err, codes.Unavailable)
	ts.Require().Equal(copies, ts.runningCopies(), "a retry must not start another copy")

	ts.fake.Tasks().Complete(copies[0])

	resp, err := ts.s.CreateVolume(ts.T().Context(), copyRestoreRequest())
	ts.Require().NoError(err)
	ts.Require().Equal(copyTestRestored, resp.GetVolume().GetVolumeId())
	ts.Require().Empty(ts.copyRecords())
}

// A clone from a PVC retried while its copy runs must not return the
// listed target as the cloned volume.
func (ts *configuredTestSuite) TestCreateVolumeCloneCopyRunning() {
	ts.useManualTasks()

	req := copyRestoreRequest()
	req.Name = "pvc-clone"
	req.VolumeContentSource = contentSource(copyTestSource, false)

	ctx, cancel := requestTimeout(ts.T().Context())
	defer cancel()

	_, err := ts.s.CreateVolume(ctx, req)
	ts.requireCode(err, codes.Unavailable)

	copies := ts.runningCopies()
	ts.Require().Len(copies, 1)

	ctx, cancel = requestTimeout(ts.T().Context())
	defer cancel()

	_, err = ts.s.CreateVolume(ctx, req)
	ts.requireCode(err, codes.Unavailable)
	ts.Require().Equal(copies, ts.runningCopies(), "a retry must not start another copy")

	ts.fake.Tasks().Complete(copies[0])

	resp, err := ts.s.CreateVolume(ts.T().Context(), req)
	ts.Require().NoError(err)
	ts.Require().Equal("cluster-1/pve-1/local-lvm/vm-9999-pvc-clone", resp.GetVolume().GetVolumeId())
	ts.Require().Equal(contentSource(copyTestSource, false), resp.GetVolume().GetContentSource())
	ts.Require().Empty(ts.copyRecords())
}

// Deleting a snapshot whose copy was recorded drops the record with it.
func (ts *configuredTestSuite) TestDeleteSnapshotDropsCopyRecord() {
	ts.useManualTasks()

	upid := ts.startSnapshotCopy(ts.s)

	done := make(chan error, 1)

	go func() {
		_, err := ts.s.DeleteSnapshot(ts.T().Context(), &proto.DeleteSnapshotRequest{SnapshotId: copyTestSnapshot})
		done <- err
	}()

	// The delete runs as a task too: finish it, the copy stays running.
	ts.Eventually(func() bool {
		for _, t := range ts.fake.Tasks().Running() {
			if t != upid {
				ts.fake.Tasks().Complete(t)

				return true
			}
		}

		return false
	}, 5*time.Second, 10*time.Millisecond)

	ts.Require().NoError(<-done)
	ts.Require().Empty(ts.copyRecords())
}

// fakeKube returns the suite's fake Kubernetes client, to inject faults.
func (ts *configuredTestSuite) fakeKube() *k8sfake.Clientset {
	kc, ok := ts.kclient.(*k8sfake.Clientset)
	ts.Require().True(ok)

	return kc
}

// failLeaseRequests makes the first n verb requests on Leases fail.
func (ts *configuredTestSuite) failLeaseRequests(verb string, n int32) {
	var seen atomic.Int32

	ts.fakeKube().PrependReactor(verb, "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if seen.Add(1) <= n {
			return true, nil, errors.New("leases " + verb + " refused")
		}

		return false, nil, nil
	})
}

// A copy claimed after the first check but before the target is read, as
// by another controller, must not have its target reported as ready.
func (ts *configuredTestSuite) TestCreateSnapshotClaimedAfterCheck() {
	ts.useManualTasks()

	snap, err := volume.NewVolumeFromVolumeID(copyTestSnapshot)
	ts.Require().NoError(err)

	// Another controller claims the target and starts its copy.
	task, err := ts.fake.Client(ts.T()).Nodes("pve-1").Storage().Content("local-lvm").Copy(ts.T().Context(),
		"vm-9999-pvc-exist", &storage.CopyOptions{Target: "vm-9999-snap-copy"})
	ts.Require().NoError(err)

	now := metav1.NewMicroTime(time.Now())
	_, err = ts.kclient.CoordinationV1().Leases(testcluster.ControllerNamespace).Create(ts.T().Context(), &coordinationv1.Lease{
		Name:      copytask.LeaseName(snap),
		Namespace: testcluster.ControllerNamespace,
		Labels:    map[string]string{copytask.Label: "true"},
		Annotations: map[string]string{
			copytask.ClaimAnnotation: "other-controller",
			copytask.NodeAnnotation:  "pve-1",
			copytask.UPIDAnnotation:  task.UPID(),
		},
		Spec: coordinationv1.LeaseSpec{AcquireTime: &now},
	}, metav1.CreateOptions{})
	ts.Require().NoError(err)

	// This request's first check ran before the claim.
	var gets atomic.Int32

	ts.fakeKube().PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		if gets.Add(1) == 1 {
			return true, nil, apierrors.NewNotFound(coordinationv1.Resource("leases"), copytask.LeaseName(snap))
		}

		return false, nil, nil
	})

	ctx, cancel := requestTimeout(ts.T().Context())
	defer cancel()

	_, err = ts.s.CreateSnapshot(ctx, copySnapshotRequest())
	ts.requireCode(err, codes.Unavailable)
}

// The volume is deleted even when its copy record cannot be read; the
// request fails so that its retry drops the record.
func (ts *configuredTestSuite) TestDeleteSnapshotCopyRecordUnreadable() {
	_, err := ts.s.CreateSnapshot(ts.T().Context(), copySnapshotRequest())
	ts.Require().NoError(err)

	ts.failLeaseRequests("get", 1)

	_, err = ts.s.DeleteSnapshot(ts.T().Context(), &proto.DeleteSnapshotRequest{SnapshotId: copyTestSnapshot})
	ts.requireCode(err, codes.Internal)
	ts.Require().False(ts.snapshotListed(), "the volume is deleted all the same")

	_, err = ts.s.DeleteSnapshot(ts.T().Context(), &proto.DeleteSnapshotRequest{SnapshotId: copyTestSnapshot})
	ts.Require().NoError(err)
}

// A record that could not be dropped with its volume is dropped by the
// retry of the delete, which finds the volume gone.
func (ts *configuredTestSuite) TestDeleteSnapshotCopyRecordStranded() {
	// The copy finished, but its record could not be dropped.
	ts.failLeaseRequests("delete", 1)

	_, err := ts.s.CreateSnapshot(ts.T().Context(), copySnapshotRequest())
	ts.requireCode(err, codes.Unavailable)
	ts.Require().True(ts.snapshotListed())
	ts.Require().Len(ts.copyRecords(), 1)

	ts.failLeaseRequests("delete", 1)

	_, err = ts.s.DeleteSnapshot(ts.T().Context(), &proto.DeleteSnapshotRequest{SnapshotId: copyTestSnapshot})
	ts.requireCode(err, codes.Internal)
	ts.Require().False(ts.snapshotListed(), "the volume is deleted")
	ts.Require().Len(ts.copyRecords(), 1, "the record survives the failed drop")

	_, err = ts.s.DeleteSnapshot(ts.T().Context(), &proto.DeleteSnapshotRequest{SnapshotId: copyTestSnapshot})
	ts.Require().NoError(err)
	ts.Require().Empty(ts.copyRecords(), "the retry drops the record")
}

// A delete that finds the volume gone leaves a copy claimed into it since:
// it waits for that copy rather than drop its record.
func (ts *configuredTestSuite) TestDeleteSnapshotGoneCopyStarting() {
	snap, err := volume.NewVolumeFromVolumeID(copyTestSnapshot)
	ts.Require().NoError(err)

	// Another request has just claimed the target: its copy has not
	// started, so the target is not listed.
	now := metav1.NewMicroTime(time.Now())
	_, err = ts.kclient.CoordinationV1().Leases(testcluster.ControllerNamespace).Create(ts.T().Context(), &coordinationv1.Lease{
		Name:      copytask.LeaseName(snap),
		Namespace: testcluster.ControllerNamespace,
		Labels:    map[string]string{copytask.Label: "true"},
		Annotations: map[string]string{
			copytask.ClaimAnnotation:  "starting",
			copytask.NodeAnnotation:   "pve-1",
			copytask.TargetAnnotation: snap.VolumeID(),
		},
		Spec: coordinationv1.LeaseSpec{AcquireTime: &now},
	}, metav1.CreateOptions{})
	ts.Require().NoError(err)

	_, err = ts.s.DeleteSnapshot(ts.T().Context(), &proto.DeleteSnapshotRequest{SnapshotId: copyTestSnapshot})
	ts.requireCode(err, codes.Unavailable)
	ts.Require().Len(ts.copyRecords(), 1, "the starting copy's record stays")
}

// A delete of a disk absent from its zone leaves a copy of the same disk
// name into another zone alone.
func (ts *configuredTestSuite) TestDeleteSnapshotGoneOtherZone() {
	ts.useManualTasks()
	ts.startSnapshotCopy(ts.s)

	_, err := ts.s.DeleteSnapshot(ts.T().Context(), &proto.DeleteSnapshotRequest{SnapshotId: "cluster-1/pve-2/local-lvm/vm-9999-snap-copy"})
	ts.Require().NoError(err)
	ts.Require().Len(ts.copyRecords(), 1, "the other zone's copy keeps its record")
}

// The copytask package cannot import the driver name: its label and
// annotations must still carry it.
func TestCopyTaskLabelsUseDriverName(t *testing.T) {
	for _, key := range []string{
		copytask.Label,
		copytask.UPIDAnnotation,
		copytask.NodeAnnotation,
		copytask.SourceAnnotation,
		copytask.TargetAnnotation,
		copytask.ClaimAnnotation,
		copytask.DiscardAnnotation,
		copytask.DiscardTimeAnnotation,
	} {
		if !strings.HasPrefix(key, csi.DriverName+"/") {
			t.Errorf("%s does not start with the driver name %s", key, csi.DriverName)
		}
	}
}
