# Fast answers to common questions

## Can PV/PVC migrate between Proxmox nodes?

The __local storages__ can't be migrated between Proxmox nodes automatically.
But you can do it manually by following tool [pvecsictl](../docs/pvecsictl.md)

The __shared storages__ like nfs, ceph can be migrated between Proxmox nodes automatically.

## Can I migrate a VM between Proxmox nodes with a PVC?

Kubernetes has many immutable objects, and PersistentVolumeClaim (PVC) is one of them.
Theoretically, you can migrate a VM with a PVC if all disk volumes are located on shared storage.

Plugin requires the node label `topology.kubernetes.io/region` to be set properly, and `topology.kubernetes.io/zone` on nodes that use local (non-shared) storage.
If all volumes are located on shared storage, the zone label can be omitted, and nothing needs to be updated after a VM migration.
Proxmox CCM (and many other CCMs) uses [Cloud-Provider](https://github.com/kubernetes/cloud-provider.git) framework, which does not support label updates after the node initialization. So, you need to update the labels manually after VM migration or use Proxmox CCM. Proxmox CCM will update the labels automatically.

Make sure that other kubernetes components like CNI can handle the node labels changes.

## Does the zone label have to match the Proxmox node name exactly?

Not exactly: a difference in letter case only is accepted, but the label must still name an existing Proxmox node.
If the Proxmox node is `PVE-01`, a `topology.kubernetes.io/zone` label of `pve-01` is matched to that node and the plugin uses `PVE-01` in Proxmox API requests.
The label itself is kept unchanged in PV topology and volume IDs, so `pve-01` stays in those values.
An unknown label, such as `pve-99` when no such node exists, returns a `NotFound` error like `zone pve-99 not found in cluster`.
If several Proxmox nodes differ only in case (`pve-01` and `PVE-01`), a label with the exact spelling of one of them picks that node, and any other spelling is rejected as ambiguous.

## Create a PV/PVC with already existing disk

If you have a disk already created in Proxmox, you can use it with the CSI plugin.
First, you need to create a PV/PVC with special disk name and the storage class name.
The size of the PersistentVolume must be the same as the disk size.

```yaml
apiVersion: v1
kind: PersistentVolume
metadata:
  name: pvc-test
spec:
  accessModes:
    - ReadWriteOnce
  capacity:
    storage: 10Gi
  csi:
    driver: csi.proxmox.sinextra.dev
    fsType: xfs
    volumeAttributes:
      storage: zfs
    volumeHandle: dev-1/pve-m-4/zfs/vm-100-disk-1
  storageClassName: proxmox-zfs
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: storage-test-0
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 10Gi
  storageClassName: proxmox-zfs
  volumeName: pvc-test
```

The disk name is `vm-100-disk-1`, and the storage class name is `proxmox-zfs`.

## Device is not found error

In rare cases, you may see the following error in the pod events:

```shell
MountVolume.MountDevice failed for volume "pvc-a5aed967-e96a-482a-a12f-212f81b9a1f8":
rpc error: code = InvalidArgument desc = device /dev/disk/by-id/wwn-0x5056432d49443032 is not found
```

This error occurs in some Intel architectures with SCSI controller `VirtIO SCSI Single`, and the disk is not visible in Linux.
The solution is to change the SCSI controller to `VirtIO SCSI` in the Proxmox VM configuration.

## How to change encrypted disk secret key?

The secret key cannot be change through kubernetes API, but you can use the following instructions.
Before starting, read the good explanation of the [cryptsetup](https://wiki.archlinux.org/title/Dm-crypt/Device_encryption) tool.

First, you need to run the pod with secured PVC, then you need to define the csi-plugin pod running on the same node as the pod with the PVC.

Lets say the csi-plugin pod name is `proxmox-csi-plugin-node-hjchn` and `/dev/sdb` is the disk you want to change the secret key for.

```shell
# Check the disk
kubectl -n csi-proxmox exec -ti proxmox-csi-plugin-node-hjchn -- /sbin/cryptsetup luksDump /dev/sdb
# Check the passphrase
kubectl -n csi-proxmox exec -ti proxmox-csi-plugin-node-hjchn -- /sbin/cryptsetup luksOpen --test-passphrase -v /dev/sdb
```

Add the new passphrase to the disk

```shell
# Add the new passphrase
kubectl -n csi-proxmox exec -ti proxmox-csi-plugin-node-hjchn -- /sbin/cryptsetup luksAddKey /dev/sdb
# Check the new passphrase
kubectl -n csi-proxmox exec -ti proxmox-csi-plugin-node-hjchn -- /sbin/cryptsetup luksOpen --test-passphrase -v /dev/sdb
# Check the disk
kubectl -n csi-proxmox exec -ti proxmox-csi-plugin-node-hjchn -- /sbin/cryptsetup luksDump /dev/sdb
```

After you have added the new passphrase, you can remove the old one.
And change the passphrase in kubernetes secret resource.

```shell
# Remove the old passphrase
kubectl -n csi-proxmox exec -ti proxmox-csi-plugin-node-hjchn -- /sbin/cryptsetup luksRemoveKey /dev/sdb
```

## Can I use terraform with Proxmox CSI?

Yes, you can. And I recommend it.
Do not forget to set ignore changes for all disk. Otherwise, terraform will remove the dynamic PV/PVCs on every apply.

```hcl
# bpg/proxmox plugin

resource "proxmox_virtual_environment_vm" "vm" {

  lifecycle {
    ignore_changes = [
      disk,
    ]
  }
```

## Can I use only one shared storage class in the cluster?

Yes, you can use only one shared storage class in the cluster.
To avoid unnecessary API calls, you can disable disk capacity gathering in the plugin.

```yaml
# Helm chart values.yaml

options:
  enableCapacity: false
```

## MountVolume failed: InvalidArgument desc = device /dev/disk/by-id/wwn-xxx is not found

`MountVolume.MountDevice failed for volume pvc-xxx with the error: rpc error: code = InvalidArgument desc = device /dev/disk/by-id/wwn-xxx is not found.`

This usually happens when the Linux kernel does not initialize the block device.
Please check the kernel dmesg logs for related errors.

Try changing the disk controller type from `virtio-scsi-single` to `virtio-scsi-pci` on proxmox VM side.
