# Plugin configuration file

This file is used to configure the Proxmox CSI driver plugin.

```yaml
features:
  # Provider type
  provider: default|capmox
  # Controller VM ID. Must be greater than 100.
  # Default is 9999, which is a safe value that is unlikely to conflict with existing VMs.
  # You can change it if needed, but make sure to choose a value that is not used by any existing VM in your Proxmox cluster.
  controllerVmID: 9999

clusters:
  # List of Proxmox clusters
  - url: https://cluster-api-1.exmple.com:8006/api2/json
    # Skip the certificate verification, if needed
    insecure: false
    # CA bundle to trust, if the certificate is not signed by a public CA
    ca_file: "/etc/pve-ca/pve-root-ca.pem"          # Optional
    # Proxmox api token
    token_id: "kubernetes-csi@pve!csi"
    token_secret: "secret"
    # Or read the token from files instead of token_id and token_secret:
    # token_id_file: "/etc/proxmox/token_id"
    # token_secret_file: "/etc/proxmox/token_secret"
    # Region name, which is cluster name
    region: Region-1

  # Add more clusters if needed
  - url: https://cluster-api-2.exmple.com:8006/api2/json
    insecure: false
    token_id: "kubernetes-csi@pve!csi"
    token_secret: "secret"
    region: Region-2
```

## Cluster list

You can define multiple clusters in the `clusters` section.

* `url` - The URL of the Proxmox cluster API.
* `insecure` - Set to `true` to skip TLS certificate verification.
* `ca_file` - The path, or a comma-separated list of paths, to PEM CA bundles to trust. Use it when the Proxmox certificate is self-signed, for example the default one signed by `/etc/pve/pve-root-ca.pem`. The file must be readable by the controller: with the Helm chart, mount it outside `/etc/proxmox`, which holds only the cloud config, for example with `extraVolumes` and `extraVolumeMounts` as in [Multi-tenant deployments](multi-tenancy.md#proxmox-setup).
* `token_id` - The Proxmox API token ID.
* `token_id_file` - The path to a file containing the Proxmox API token ID. This is an alternative to `token_id`: set one or the other, not both.
* `token_secret` - The Proxmox API token secret.
* `token_secret_file` - The path to a file containing the Proxmox API token secret. This is an alternative to `token_secret`: set one or the other, not both.
* `region` - The name of the region, which is also used as `topology.kubernetes.io/region` label.

## Feature flags

* `provider` - Set the provider type. The default is `default`, which uses provider-id to define the Proxmox VM ID. The `capmox` value is used for working with the Cluster API for Proxmox (CAPMox).
* `controllerVmID` - The VM ID the controller uses in the names of the volumes it creates (`vm-<controllerVmID>-...`). The default is `9999`, which is also used when the key is missing or set to `0`; any other value must be greater than `100`. The key is case-sensitive: a misspelled key such as `controllerVMID` is ignored and the default is used.
