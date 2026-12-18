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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pxpool "github.com/sergelogvinov/go-proxmox-pool"
	csiconfig "github.com/sergelogvinov/proxmox-csi-plugin/pkg/config"
	"github.com/sergelogvinov/proxmox-csi-plugin/pkg/tools/zfs"
)

const testPool = "rpool/data"

// fakeZFS models one node's pool with ZFS's rules: destroy without -r refuses while
// snapshots exist, and a deferred-destroyed snapshot goes with its last clone.
type fakeZFS struct {
	mu         sync.Mutex
	datasets   map[string]*fakeDataset
	failSweeps int // the next n RetiredDatasets calls fail
}

type fakeDataset struct {
	origin   string               // "<dataset>@<snap>" or ""
	snaps    map[string]time.Time // name -> creation
	deferred map[string]bool      // deferred destroy pending
	retired  bool
	busy     bool
}

func newFakeZFS(disks ...string) *fakeZFS {
	f := &fakeZFS{datasets: map[string]*fakeDataset{}}
	for _, d := range disks {
		f.add(testPool+"/"+d, "")
	}

	return f
}

func (f *fakeZFS) SnapshotExists(_ context.Context, _, ds, snap string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	d, ok := f.datasets[ds]
	if !ok {
		return false, nil
	}

	_, ok = d.snaps[snap]

	return ok, nil
}

func (f *fakeZFS) CreateSnapshot(_ context.Context, _, ds, snap string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.datasets[ds].snaps[snap] = time.Unix(1700000000+int64(len(f.datasets[ds].snaps)), 0)

	return nil
}

func (f *fakeZFS) CloneSnapshot(_ context.Context, _, src, snap, dest string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.add(dest, src+"@"+snap)

	return nil
}

func (f *fakeZFS) DestroySnapshot(_ context.Context, _, ds, snap string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if d, ok := f.datasets[ds]; ok {
		d.deferred[snap] = true
	}

	f.reap()

	return nil
}

func (f *fakeZFS) SnapshotInfo(_ context.Context, _, ds, snap string) (int64, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return 10 * GiB, f.datasets[ds].snaps[snap], nil
}

func (f *fakeZFS) HasSnapshots(_ context.Context, _, ds string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	d, ok := f.datasets[ds]

	return ok && len(d.snaps) > 0, nil
}

func (f *fakeZFS) RetiredDatasets(_ context.Context, _, _ string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failSweeps > 0 {
		f.failSweeps--

		return nil, errors.New("connection reset")
	}

	var out []string

	for name, d := range f.datasets {
		if d.retired {
			out = append(out, name)
		}
	}

	sort.Strings(out)

	return out, nil
}

func (f *fakeZFS) Retire(_ context.Context, _, ds string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.datasets[ds].retired = true

	return nil
}

func (f *fakeZFS) IsRetired(_ context.Context, _, ds string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	d, ok := f.datasets[ds]
	if !ok {
		return false, zfs.ErrNotFound
	}

	return d.retired, nil
}

func (f *fakeZFS) DestroyRetired(_ context.Context, _, ds string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	d, ok := f.datasets[ds]

	switch {
	case !ok:
		return true, "", nil
	case !d.retired || len(d.snaps) > 0:
		return false, "", nil
	case d.busy:
		return false, "", errors.New("dataset is busy")
	}

	origin, _, _ := strings.Cut(d.origin, "@")

	delete(f.datasets, ds)
	f.reap()

	return true, origin, nil
}

func (f *fakeZFS) add(ds, origin string) {
	f.datasets[ds] = &fakeDataset{origin: origin, snaps: map[string]time.Time{}, deferred: map[string]bool{}}
}

// reap removes deferred-destroyed snapshots that have no clones left.
func (f *fakeZFS) reap() {
	for name, d := range f.datasets {
		for snap := range d.deferred {
			clones := 0

			for _, o := range f.datasets {
				if o.origin == name+"@"+snap {
					clones++
				}
			}

			if clones == 0 {
				delete(d.snaps, snap)
				delete(d.deferred, snap)
			}
		}
	}
}

// destroyVolume is what Proxmox's volume delete does: zfs destroy -r.
func (f *fakeZFS) destroyVolume(ds string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.datasets, ds)
	f.reap()
}

func (f *fakeZFS) exists(disk string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	_, ok := f.datasets[testPool+"/"+disk]

	return ok
}

func (f *fakeZFS) disks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, 0, len(f.datasets))
	for name := range f.datasets {
		out = append(out, strings.TrimPrefix(name, testPool+"/"))
	}

	sort.Strings(out)

	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(map[string]any{"data": v}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// newZFSTestController returns a controller whose Proxmox API lists and deletes the fake
// pool's volumes.
func newZFSTestController(t *testing.T, fz *fakeZFS) *ControllerService {
	t.Helper()

	const content = "/api2/json/nodes/node-1/storage/local-zfs/content"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch p := r.URL.Path; {
		case p == "/api2/json/storage":
			writeJSON(w, []map[string]any{{"storage": "local-zfs", "type": "zfspool", "pool": testPool, "content": "images"}})
		case p == "/api2/json/cluster/resources":
			writeJSON(w, []map[string]any{
				{"type": "node", "node": "node-1", "status": "online"},
				{"type": "storage", "node": "node-1", "storage": "local-zfs", "status": "available"},
			})
		case p == "/api2/json/nodes/node-1/storage/local-zfs/status":
			writeJSON(w, map[string]any{"type": "zfspool", "active": true, "enabled": true, "total": 100 * GiB, "avail": 90 * GiB})
		case p == content && r.Method == http.MethodGet:
			disks := fz.disks()

			items := make([]map[string]any, 0, len(disks))
			for _, d := range disks {
				items = append(items, map[string]any{"volid": "local-zfs:" + d, "size": 10 * GiB, "format": "raw", "vmid": 9999})
			}

			writeJSON(w, items)
		case strings.HasPrefix(p, content+"/") && r.Method == http.MethodDelete:
			volid := strings.TrimPrefix(p, content+"/")
			fz.destroyVolume(testPool + "/" + strings.TrimPrefix(volid, "local-zfs:"))
			writeJSON(w, "UPID:node-1:00000001:00000001:00000001:imgdel:"+volid+":root@pam:")
		case strings.HasSuffix(p, "/status") && strings.Contains(p, "/tasks/"):
			writeJSON(w, map[string]any{"status": "stopped", "exitstatus": "OK"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	px, err := pxpool.NewProxmoxPool([]*pxpool.ClusterConfig{
		{Region: "region-1", URL: srv.URL + "/api2/json", Insecure: true, TokenID: "csi@pve!csi", TokenSecret: "secret"},
	})
	require.NoError(t, err)

	ctrl := &ControllerService{pxpool: px, Provider: csiconfig.ProviderDefault, vmID: 9999}
	ctrl.zfs = &zfsFeature{client: fz, storages: map[string]bool{"local-zfs": true}, nodeHosts: map[string]string{"region-1/node-1": "10.0.0.1"}}
	ctrl.Init()

	return ctrl
}

var node1 = &csi.Topology{Segments: map[string]string{"topology.kubernetes.io/region": "region-1", "topology.kubernetes.io/zone": "node-1"}}

func snapshotOf(t *testing.T, ctrl *ControllerService, disk, name string) string {
	t.Helper()

	resp, err := ctrl.CreateSnapshot(context.Background(), snapshotRequest(disk, name))
	require.NoError(t, err)

	return resp.Snapshot.SnapshotId
}

func snapshotRequest(disk, name string) *csi.CreateSnapshotRequest {
	return &csi.CreateSnapshotRequest{
		SourceVolumeId: "region-1/node-1/local-zfs/" + disk, Name: name, Parameters: map[string]string{"snapshotMethod": "zfs"},
	}
}

func volumeRequest(name, snapshotID string) *csi.CreateVolumeRequest {
	req := &csi.CreateVolumeRequest{
		Name:          name,
		CapacityRange: &csi.CapacityRange{RequiredBytes: 10 * GiB},
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
		Parameters:                map[string]string{"storage": "local-zfs"},
		AccessibilityRequirements: &csi.TopologyRequirement{Requisite: []*csi.Topology{node1}},
	}
	if snapshotID != "" {
		req.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{
			Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: snapshotID},
		}}
	}

	return req
}

func restore(t *testing.T, ctrl *ControllerService, snapshotID, name string) string {
	t.Helper()

	resp, err := ctrl.CreateVolume(context.Background(), volumeRequest(name, snapshotID))
	require.NoError(t, err)

	return resp.Volume.VolumeId
}

func deleteVolume(t *testing.T, ctrl *ControllerService, disk string) {
	t.Helper()

	_, err := ctrl.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "region-1/node-1/local-zfs/" + disk})
	require.NoError(t, err)
}

func deleteSnapshot(t *testing.T, ctrl *ControllerService, snapshotID string) {
	t.Helper()

	_, err := ctrl.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{SnapshotId: snapshotID})
	require.NoError(t, err)
}

func TestNativeZFSSnapshotLifecycle(t *testing.T) {
	fz := newFakeZFS("vm-9999-pvc-src")
	ctrl := newZFSTestController(t, fz)

	snap := snapshotOf(t, ctrl, "vm-9999-pvc-src", "snapshot-1")
	assert.Equal(t, "region-1/node-1/local-zfs/vm-9999-pvc-src@snapshot-1", snap)
	assert.Equal(t, "region-1/node-1/local-zfs/vm-9999-pvc-restored", restore(t, ctrl, snap, "pvc-restored"))

	deleteSnapshot(t, ctrl, snap) // deferred: the clone keeps it
	assert.Contains(t, fz.datasets[testPool+"/vm-9999-pvc-src"].snaps, "snapshot-1")

	deleteVolume(t, ctrl, "vm-9999-pvc-restored")
	assert.Empty(t, fz.datasets[testPool+"/vm-9999-pvc-src"].snaps)
}

// A snapshot outlives its source; the retired source goes with its last dependent.
func TestNativeZFSSnapshotOutlivesSource(t *testing.T) {
	fz := newFakeZFS("vm-9999-pvc-src")
	ctrl := newZFSTestController(t, fz)

	snap := snapshotOf(t, ctrl, "vm-9999-pvc-src", "snapshot-1")

	deleteVolume(t, ctrl, "vm-9999-pvc-src")
	require.True(t, fz.exists("vm-9999-pvc-src"))

	restore(t, ctrl, snap, "pvc-after")
	deleteSnapshot(t, ctrl, snap)
	assert.True(t, fz.exists("vm-9999-pvc-src"), "the clone still needs it")

	deleteVolume(t, ctrl, "vm-9999-pvc-after")
	assert.Empty(t, fz.disks())
}

// Snapshots of a clone keep the chain; the cleanup walks it in one pass.
func TestNativeZFSCloneChain(t *testing.T) {
	fz := newFakeZFS("vm-9999-pvc-a")
	ctrl := newZFSTestController(t, fz)

	snapA := snapshotOf(t, ctrl, "vm-9999-pvc-a", "snapshot-a")
	restore(t, ctrl, snapA, "pvc-b")
	snapB := snapshotOf(t, ctrl, "vm-9999-pvc-b", "snapshot-b")

	deleteVolume(t, ctrl, "vm-9999-pvc-a")
	deleteSnapshot(t, ctrl, snapA)
	deleteVolume(t, ctrl, "vm-9999-pvc-b")
	assert.Equal(t, []string{"vm-9999-pvc-a", "vm-9999-pvc-b"}, fz.disks())

	deleteSnapshot(t, ctrl, snapB)
	assert.Empty(t, fz.disks())
}

// The cleanup's failures never fail a deletion, and any later cleanup finishes the work.
func TestNativeZFSCleanupFailures(t *testing.T) {
	fz := newFakeZFS("vm-9999-pvc-src", "vm-9999-pvc-busy", "vm-8888-pvc-foreign", "vm-9999-pvc-other")
	ctrl := newZFSTestController(t, fz)

	fz.datasets[testPool+"/vm-9999-pvc-busy"].retired = true
	fz.datasets[testPool+"/vm-9999-pvc-busy"].busy = true
	fz.datasets[testPool+"/vm-8888-pvc-foreign"].retired = true

	snap := snapshotOf(t, ctrl, "vm-9999-pvc-src", "snapshot-1")
	deleteVolume(t, ctrl, "vm-9999-pvc-src")

	fz.failSweeps = 1

	deleteSnapshot(t, ctrl, snap) // succeeds although its cleanup fails
	assert.True(t, fz.exists("vm-9999-pvc-src"))

	deleteSnapshot(t, ctrl, snapshotOf(t, ctrl, "vm-9999-pvc-other", "snapshot-2")) // and despite the busy one
	assert.False(t, fz.exists("vm-9999-pvc-src"), "a later cleanup finished it")
	assert.True(t, fz.exists("vm-9999-pvc-busy"))
	assert.True(t, fz.exists("vm-8888-pvc-foreign"), "another controller's dataset is left alone")
}

func TestNativeZFSSnapshotRules(t *testing.T) {
	fz := newFakeZFS("vm-9999-pvc-src", "vm-10000-pvc-replica")
	ctrl := newZFSTestController(t, fz)
	ctx := context.Background()

	first, err := ctrl.CreateSnapshot(ctx, snapshotRequest("vm-9999-pvc-src", "snapshot-1"))
	require.NoError(t, err)

	deleteVolume(t, ctrl, "vm-9999-pvc-src")

	// A retry returns the snapshot taken before the volume was retired, with its own time.
	again, err := ctrl.CreateSnapshot(ctx, snapshotRequest("vm-9999-pvc-src", "snapshot-1"))
	require.NoError(t, err)
	assert.Equal(t, first.Snapshot.CreationTime.AsTime(), again.Snapshot.CreationTime.AsTime())

	_, err = ctrl.CreateSnapshot(ctx, snapshotRequest("vm-9999-pvc-src", "snapshot-2"))
	assert.ErrorContains(t, err, "being deleted")

	_, err = ctrl.CreateSnapshot(ctx, snapshotRequest("vm-10000-pvc-replica", "snapshot-1"))
	assert.ErrorContains(t, err, "replicated volumes")
}

func TestNativeZFSRestoreRules(t *testing.T) {
	fz := newFakeZFS("vm-9999-pvc-src")
	ctrl := newZFSTestController(t, fz)
	ctx := context.Background()

	snap := snapshotOf(t, ctrl, "vm-9999-pvc-src", "snapshot-1")

	req := volumeRequest("pvc-rep", snap)
	req.Parameters["replicate"] = "true"
	req.Parameters["replicateZones"] = "node-1"
	_, err := ctrl.CreateVolume(ctx, req)
	assert.ErrorContains(t, err, "replicated volume")

	// The snapshot's node, whatever is preferred, and also without any topology.
	node2 := &csi.Topology{Segments: map[string]string{"topology.kubernetes.io/region": "region-1", "topology.kubernetes.io/zone": "node-2"}}
	req = volumeRequest("pvc-pref", snap)
	req.AccessibilityRequirements = &csi.TopologyRequirement{Requisite: []*csi.Topology{node1, node2}, Preferred: []*csi.Topology{node2}}
	resp, err := ctrl.CreateVolume(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "region-1/node-1/local-zfs/vm-9999-pvc-pref", resp.Volume.VolumeId)

	req = volumeRequest("pvc-none", snap)
	req.AccessibilityRequirements = nil
	resp, err = ctrl.CreateVolume(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "region-1/node-1/local-zfs/vm-9999-pvc-none", resp.Volume.VolumeId)

	// A retired disk is not reused.
	deleteVolume(t, ctrl, "vm-9999-pvc-src")
	_, err = ctrl.CreateVolume(ctx, volumeRequest("pvc-src", ""))
	assert.ErrorContains(t, err, "kept for its snapshots")
}

func TestResolveZFSHost(t *testing.T) {
	ctrl := &ControllerService{zfs: &zfsFeature{nodeHosts: map[string]string{"r1/pve-2": "10.0.1.2", "pve-3": "10.0.0.3"}}}

	for _, c := range []struct{ region, node, want string }{
		{"r1", "pve-2", "10.0.1.2"}, {"r2", "pve-2", "pve-2"}, {"r2", "pve-3", "10.0.0.3"},
	} {
		host, err := ctrl.resolveZFSHost(c.region, c.node)
		require.NoError(t, err)
		assert.Equal(t, c.want, host)
	}

	_, err := ctrl.resolveZFSHost("r1", "")
	assert.Error(t, err)
}
