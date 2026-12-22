# Native ZFS VolumeSnapshots Design

## Motivation

In `proxmox-csi-plugin`, `CreateSnapshot` currently calls `copyVolume` (`POST /nodes/{node}/storage/{storage}/content/{volume}` — Proxmox `imgcopy`), which:

1. Performs a full-volume copy on every snapshot instead of copy-on-write.
2. Requires `root@pam` password/ticket auth (`protected => 1` on Proxmox's storage `copy` endpoint, rejecting API tokens; see #669).

Testing against Proxmox VE 9.2 (`PVE/Storage/ZFSPoolPlugin.pm` and `PVE/API2/Qemu.pm`) shows that:
- `POST /nodes/{node}/qemu/{vmid}/snapshot` works with an API token (`VM.Snapshot`) and creates a `zfs snapshot`.
- However, `POST /nodes/{node}/qemu/{vmid}/clone --snapname <snap>` checks `ZFSPoolPlugin::volume_has_feature`, where `clone` only allows `{ base => 1 }` and `copy` only allows `{ base => 1, current => 1 }` — neither supports `snap`. Restoring a `VolumeSnapshot` into a new PVC on `zfspool` therefore cannot be done through the Proxmox REST API alone.

## Architecture

### 1. Opt-in via `VolumeSnapshotClass`
Set `snapshotMethod: zfs` in `VolumeSnapshotClass.parameters`:
- Omitted / `copy` (default): Preserves existing `copyVolume` behavior.
- `zfs`: Uses native ZFS CoW snapshots (`zfs snapshot` / `zfs clone` / `zfs destroy -d`) over SSH.

### 2. Snapshot ID Format
Native ZFS snapshots use:
`<region>/<node>/<storage>/<disk>@<snapname>`

The node is the one holding the snapshot, also for replicated volumes. The presence of `@` in
`SnapshotId` routes `CreateVolume` (restore) and `DeleteSnapshot` to the ZFS path; pre-existing
`imgcopy` snapshots (without `@`) keep using `copyVolume` / `DeleteStorageVolume`.

### 3. Operations
- **CreateSnapshot**: Verifies `storageConfig.Type == "zfspool"`, resolves `<pool>` from the
  Proxmox storage config, and runs `zfs snapshot <pool>/<disk>@<snapname>` (idempotent).
  `SizeBytes` is the snapshot's own `volsize`. Crash-consistent.
- **CreateVolume (restore)**: `zfs clone <pool>/<srcDisk>@<snapname> <pool>/<destDisk>`. Proxmox's
  `ZFSPoolPlugin` sees the new zvol at once (`zfs list -t volume`).
- **DeleteSnapshot**: `zfs destroy -d <pool>/<disk>@<snapname>` (deferred: existing clones keep
  working, ZFS removes the snapshot with its last clone), then the sweep below.
- **DeleteVolume**: the volume is marked retired before anything else, so no snapshot is taken
  of it and no `CreateVolume` reuses it even if the Proxmox delete outlives the request. A volume
  that still has snapshots is not deleted. Proxmox would remove it with
  `zfs destroy -r`, taking the snapshots with it. Instead it is marked retired (user property
  `proxmox-csi:retired=on`) and stays under its name, so snapshot handles keep working. Other
  volumes are deleted through the Proxmox API as before.
- **Cleanup**: after a snapshot or a volume is deleted, the controller destroys every retired
  dataset of the pool that has no snapshots left (`zfs destroy` without `-r`, which refuses while
  snapshots or clones exist), repeating while that frees more. It keeps no state, so a later
  cleanup finishes what a failed one left. Nothing is ever promoted, so snapshots never move.
- **Concurrency**: the snapshot check, snapshot creation and the volume's deletion take a
  per-volume lock, so no snapshot is reported ready for a volume being deleted.
- **Replicated volumes** are not supported: their replicas live under other VMIDs, outside what
  the delegated key may touch. `CreateSnapshot` refuses them, and a native snapshot is not
  restored into a replicated class.
- **Restore node**: a clone lives on the snapshot's node, which is chosen whenever the requisite
  topology allows it.
- **Scope**: only the storages in `features.zfs.storages` use native snapshots and the deletion
  guard; other storages keep the copy-based behavior and are never touched over SSH.
- **Disabling the feature**: without SSH the controller cannot see native snapshots, and a Proxmox
  delete would take them with the volume. Delete every native `VolumeSnapshot` (and let the
  retired datasets go) before removing a storage from `features.zfs.storages`.

### 4. Least-Privilege Authentication
- **Proxmox API token**: `Datastore.Allocate`, `Datastore.AllocateSpace`, `Datastore.Audit`,
  `Sys.Audit`, `VM.Audit`, `VM.Config.Disk` (`Datastore.Allocate` is required by
  `DELETE /nodes/{node}/storage/{storage}/content/{volume}`). No `root@pam` password.
- **Delegated ZFS user over SSH**:
  `zfs allow -u <user> snapshot,clone,create,mount,destroy,userprop <pool>`.
- **Forced command**: `zfs allow` cannot be limited to a name prefix, so the key in
  `authorized_keys` must run [`csi-zfs-wrapper`](csi-zfs-wrapper):
  `command="CSI_ZFS_POOL=rpool/data CSI_ZFS_PREFIX=vm-9999- /usr/local/bin/csi-zfs-wrapper",no-port-forwarding,no-X11-forwarding,no-agent-forwarding,no-pty <key>`.
  Set `CSI_ZFS_POOL` to the storage's pool and `CSI_ZFS_PREFIX` to `vm-<controllerVmID>-`. A
  wrapper serves one pool: for several native storages on one node, use a key per pool.
  It allows only the exact commands the controller issues, on `<pool>/vm-<controllerVmID>-*`
  datasets, and destroys a volume dataset only when it is retired.
- **Host keys**: the controller verifies the nodes' SSH host keys from `knownHostsFile`;
  `insecureIgnoreHostKey: true` is an explicit opt-out.

### 5. Configuration

```yaml
features:
  zfs:
    storages: [local-zfs]
    sshUser: csi-zfs
    sshKeyFile: /etc/proxmox-zfs/id_ed25519
    knownHostsFile: /etc/proxmox-zfs/known_hosts
    # Optional: SSH address per node, keyed "<region>/<node>" or "<node>".
    # Default: the node name itself (never the cluster's API endpoint).
    nodeHosts:
      cluster-1/pve-1: 10.0.0.11
```

The key and `known_hosts` come from their own Secret, mounted read-only in the controller (not under `/etc/proxmox/`, the config Secret). With
the Helm chart:

```yaml
extraVolumeMounts:   # the controller's plugin container
  - name: zfs-ssh
    mountPath: /etc/proxmox-zfs
    readOnly: true
extraVolumes:
  - name: zfs-ssh
    secret:
      secretName: proxmox-csi-zfs-ssh   # keys: id_ed25519, known_hosts
      defaultMode: 0400
```

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: proxmox-zfs-native
driver: csi.proxmox.sinextra.dev
deletionPolicy: Delete
parameters:
  snapshotMethod: zfs
```
