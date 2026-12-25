## [0.10.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.9.0...v0.10.0) (2025-01-20)


### Features

* enable support for capmox ([6145c7d](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/6145c7d91cfc47c131ac453e2a90a915e5694b2b))

## [0.23.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.23.0...v0.23.1) (2026-12-25)


### Bug Fixes

* apply volume attributes class parameters on every publish ([8c7bbbb](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/8c7bbbbec7d02afdc0930e5b2991366426ff9a81))
* match zone labels to node names case-insensitively ([208dcd1](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/208dcd121edfe0432854b7986fa111c21f8530a3)), refs [#674](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/674)
* report a copied volume only after the copy ends ([7876604](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/78766049690e2b64f9eb301a7ccbe92264256374))
* skip fstrim in NodeUnstageVolume when staging path is not mounted ([fc1cd5b](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/fc1cd5bccf4a37a730ecb77871f0df74d7f4adc5)), refs [#728](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/728)

## [0.23.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.22.1...v0.23.0) (2026-11-30)


### Features

* hold claims instead of cordoning nodes in rename and swap ([debea2c](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/debea2c8e8ca68b9d15e17c227b056a597b7394d)), closes [#705](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/705)
* migrate pvc without cordoning nodes ([415932d](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/415932d8295781ca9d53ca7d8acb9a8d701cf87e))
* move rename and swap onto the rebind module ([bdd7acf](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/bdd7acf0235e8a235e1e00b6079573cd4f51342f)), closes [#700](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/700)
* trigger statefulsets after pvc migration ([4d7ff32](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/4d7ff322a96bc2699efb5747cb90d5bb0cacef6e))


### Bug Fixes

* clear binding annotations on recreated pvc ([d0eee25](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/d0eee255e81613c6d24744a44c859c1477cc185a))
* read the storage config without Datastore.Allocate ([398220d](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/398220d6cc515c662eac675849e8bf1ffd715b3f)), closes [#671](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/671)
* retain pv before deleting pvc on migrate ([44bf397](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/44bf39723a91bd933092373e60dce709a7f8b245))

## [0.22.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.22.0...v0.22.1) (2026-11-15)


### Bug Fixes

* allocate shadow vm id above taken ids for replicated volumes ([b49f500](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/b49f500e2b203247581debc394a4d516e4b9eaf2)), closes [#689](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/689)
* do not format a device that is not ready in NodeStageVolume ([fbe78d6](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/fbe78d655088875551c24bed6fe9280570652b27)), closes [#688](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/688)

## [0.22.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.21.0...v0.22.0) (2026-11-04)


### Features

* **chart:** add selinux options for node plugin and csidriver ([7a41210](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/7a4121055075bf3d18eb6bcbdf05e2999953d0c3))


### Bug Fixes

* decide volume attachment from the current vm config ([afcf430](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/afcf43088870c4efdac1d7c241e060244383105e)), closes [#664](https://github.com/sergelogvinov/proxmox-csi-plugin/issues/664)

## [0.21.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.20.0...v0.21.0) (2026-10-17)


### Features

* add WWN generation function and corresponding tests ([029639d](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/029639dfdc723da4f2cd34d63ed20fa6fe996dff))
* context7 ([585ed2e](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/585ed2e6966071707ae2c5c2a17d88b31c05d102))
* enhance namespace sweeping logic ([15e3efd](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/15e3efdd1f25adb0153229492c57a73056914efd))
* make zone label optional for shared storage ([a8288fe](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/a8288fe292a66d5bb69381f357004a3376b46741))
* proxmox volume-chain storage class ([16371ea](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/16371eac76aaec68992506cd9be3e94bc69c1e3f))
* update installation instructions ([c279cf4](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/c279cf4251fa9b89d3a661608e781f4d7706f029))


### Bug Fixes

* add test case for node without region ([f805b99](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/f805b995d820a4f8eeddec975ef83ff42a79a432))
* context7 ([f481c45](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/f481c452b5a179dc7f4971db2b4e2c2acb22f43f))
* e2e encryption ([d8e2a88](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/d8e2a884afec4a458005762dcc9aa4f3f98b7de0))
* e2e replication ([7bc4323](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/7bc4323d6bf2e62ec308b65fc745182810d3d1cb))
* rbac for snapshot ([d584780](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/d584780f64b1db1ded6f19be1c5279d212ad3684))
* refuse to clone volumes on shared storage ([6df4bd3](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/6df4bd335c8f6fe126f338615719060d6b6ef807))

## [0.20.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.19.1...v0.20.0) (2026-08-05)


### Features

* add pvecsictl clean command ([8a19f5e](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/8a19f5e6aeb8120c4e46be3e394eee375e47793c))
* allow discard to be set without ssd emulation ([12d725c](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/12d725c9a1f30810789c2b80d8c39e20995e3df7))


### Bug Fixes

* support lvm volume chains ([f0a9004](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/f0a900426f7aec29f49711ac2c7ce76f1c2a8b66))
* verify volume attachment status ([6d4a79a](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/6d4a79ab2579c8484c5170294a3f6dbfb9ccdd3c))
* volume size check ([e8c0b7d](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/e8c0b7d3b6e0ca1d4eb555598d7ea0ae7dfac1dd))

## [0.19.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.19.0...v0.19.1) (2026-06-25)


### Bug Fixes

* goreleaser cosign signing ([57e9907](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/57e9907502ac9da137f97adda18bb0f11a5bc381))
* handle shared volumes ([ba9306c](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/ba9306c866d93f6f811d943a1acee3b5ad3cf848))
* pvc migration ([51cf245](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/51cf245ab7e824e3c536e7d71b90659f0b4e7da7))

## [0.19.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.18.1...v0.19.0) (2026-06-19)


### Features

* **chart:** add option to set volumeBindingMode of storageclass ([b3f55c4](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/b3f55c4333096bdd190a7f1d9413977c256356cb))
* configurable controller VMID ([85d2949](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/85d29491d74855450c56fde53122cb04de1c5c94))


### Bug Fixes

* bump deps ([099f2d7](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/099f2d7a20700f76a2145c3eeb84471289a06670))
* cluster config credentials ([2a2ba33](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/2a2ba331a62082238096639abbfb602ef025a362))
* reset vol.Node() in checkVolume for shared storage ([1715244](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/1715244c7c6282843cf749829df0bda413b51991))
* resolve VMID from node providerID instead of VM name ([6963566](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/6963566e827cbc6950d8b90e44e375df704dfc26))

## [0.18.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.18.0...v0.18.1) (2026-04-04)


### Bug Fixes

* goreleaser ([c1d0907](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/c1d090788efcb1dff46782b4c14cb1877d72dd24))
* handle unmount when node does not exist ([f43f18f](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/f43f18fdd42764a6c296c9e4c7e509a32767d856))
* pv migrate watch ([7b8a477](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/7b8a477febad84fc70da833e93bcc1b1574af560))

## [0.18.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.17.1...v0.18.0) (2026-01-24)


### Features

* rename disk_name to diskName to follow best practices ([415d2e2](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/415d2e27bfbc691911dcc0057ebef8f4a0081857))
* use returned proxmox disk name as volumeHandle ([415d2e2](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/415d2e27bfbc691911dcc0057ebef8f4a0081857))
* use returned proxmox disk name as volumeHandle during volume ([415d2e2](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/415d2e27bfbc691911dcc0057ebef8f4a0081857))


### Bug Fixes

* remove redundant PV keep-flag check and support arbitrary VolumeIDs ([be54c6b](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/be54c6b40da108b9b9d88a6c40888a0bf3e66e16))
* remove storage pool from disk name as this is already known ([415d2e2](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/415d2e27bfbc691911dcc0057ebef8f4a0081857))
* zfs replication ([831f13b](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/831f13b2090427ab69202bfd21e3fa174245a378))

## [0.17.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.17.0...v0.17.1) (2026-01-02)


### Bug Fixes

* gorelease version ([8179b2c](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/8179b2c0c3221e90a8d02152d151b0f7b6253baf))
* storage topology ([d7d31ca](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/d7d31cad770cc8c1607013adc63624b17b079234))
* vmlock race condition ([2d34bec](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/2d34becc117b9c429e6deb14e51a9591aa4e196a))

## [0.17.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.16.0...v0.17.0) (2025-12-13)


### Features

* **chart:** add driver registrar arguments ([5d87c4b](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/5d87c4bbd47f119b7dd666f857243b0b0e4d186a))
* **chart:** support affinity for node-plugin assignment ([cb57e84](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/cb57e84c0a6caad8678a5d4143289c85c9d3ece2))


### Bug Fixes

* file storage type definition ([e0aea19](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/e0aea19dd01a3c2c2baf271d9e85374e37df77ae))

## [0.16.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.15.1...v0.16.0) (2025-11-22)


### Features

* cache for storage capacity ([edfc432](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/edfc432861e90af45b72748d3357744f5c20136d))
* **chart:** support snapshotter sidecar ([f8acb55](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/f8acb553d183b55bb120202c9af9e629dae2bf1e))
* check topology labels ([1faa701](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/1faa701e3d76939576884c78b87a90bb9e7f555c))
* full copy snapshot ([a333412](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/a3334128eac63c8557c1d5d9f85f876b933fb299))
* node discovery service by smbios ([2fccb94](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/2fccb9490468bee6156130bd82b0bc115323e734))


### Bug Fixes

* documentation ([78b4b19](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/78b4b19012247782e7467d0bcbc23f5ce1edb64b))
* goreleaser homebrew artifacts ([a2ed7f3](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/a2ed7f3d1045e36a3a54ad1c66c2ad4bad5634e8))
* handle snapshot creation with missing parameters ([3258de0](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/3258de012a2d5cf8f6c339771376f31707e44273))
* migrate default timeout ([42ad22a](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/42ad22ae04fa7b4ee594e82df579d08b73e2739e))
* volume attributes ([af7a276](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/af7a27629691f030d1ec5ffbff3240ef834fb14f))
* wait for volume to attach ([4912d43](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/4912d43f472a5bca8b1026d309a050c4dd6131bc))

## [0.15.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.15.0...v0.15.1) (2025-11-03)


### Bug Fixes

* storageclass parameters ([82ac3ac](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/82ac3acbaa64a87b68530df2e1f0a7c7179776fb))

## [0.15.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.14.0...v0.15.0) (2025-11-01)


### Features

* support vm name with fqdn ([1cf812b](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/1cf812b09e659ee22c69d5946f79e86e5c90c314))
* update distroless debian image ([f50da79](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/f50da79a6e96707cccc7c31e879f2fb644eec777))


### Bug Fixes

* backup volume attibute ([62aba00](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/62aba00732e8c91595d85b1c425ca51442af4715))

## [0.14.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.13.0...v0.14.0) (2025-10-05)


### Features

* add config options token_id_file & token_secret_file ([64dc356](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/64dc356ec37085ab8d5de4d136537e08e94c3d49))


### Bug Fixes

* **chart:** ssd parameter ([dc07d1b](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/dc07d1b1884778b5614a6c853d1e8c87d6d5cb3c))
* pveum role add command missing '.Disk' in install.md ([ea55e23](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/ea55e23f07496626779de896deab0c1303f47c79))

## [0.13.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.12.1...v0.13.0) (2025-07-20)


### Features

* **chart:** customize pod labels ([93c1175](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/93c11750ac952ce006ebe50758e95f4e1f85c61b))
* concurrent attach/detach pv ([3db4ca4](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/3db4ca40b8a301bb8c0426db34c23d12939f24bf))
* get capacity with shared storages ([fa9c34b](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/fa9c34bc0803236e793a7ce60fcc2c15af94ec05))
* qcow2 storage format ([8576e3c](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/8576e3ca1405826255dd7af48a418f19b4a70742))


### Bug Fixes

* concurrent attach/detach pv ([af365ca](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/af365cadd632689b2f1b0bfaaf1a024c6cf1239c))
* get volume annotation ([5528f1d](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/5528f1d0706196e3a57a3c73b0f9ea35ceb4cc80))

## [0.12.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.12.0...v0.12.1) (2025-06-10)


### Bug Fixes

* unpublish when the node no longer exists ([a5d8c70](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/a5d8c70240602788baf93c294bd1366c0fc06486))

## [0.12.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.11.0...v0.12.0) (2025-06-09)


### Features

* **chart:** add CSIStorageCapacity as option ([2a0f8c7](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/2a0f8c75fde0fd3cf421dbba7167f0ca46f505b7))
* configurable maximum volume attachments per node ([0a4a98f](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/0a4a98ffedef116d91d20cf60a8b9bb02e30e490))
* enforce single commit requirement ([f7b6ff1](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/f7b6ff1bb570e28dc3b26521507748025fde0016))
* lifecycle management for pv ([0f7cd72](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/0f7cd7237029ab20ef94e44b43c457785c834614))


### Bug Fixes

* **chart:** add missing volumeattributesclasses rule to ClusterRole ([1f10218](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/1f10218dce4c78191d390b5fa839c6cd2516e33e))
* empty named vms ([2da5ee4](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/2da5ee4c2450cbc00c7a38bb032ac7ee6fd74ded))
* remove the pv from the dead node ([b0bcd03](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/b0bcd037611e1a97119d5593baed41156fc64218))

## [0.11.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.10.0...v0.11.0) (2025-02-08)


### Features

* allow ovverid backup attribute ([2fada12](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/2fada12f0a0305a7083debff4c94b088b721cf04))
* support different disk id ([e3a25c2](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/e3a25c26a2152d8605fef42e8b0c7e2b3b3c26c4))
* support volume attributes class ([bab93fb](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/bab93fb05355f4e65995b60a7ec003b129fbe984))
* volume replication ([0b66712](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/0b667121a527b01652a773f3274af7f65dc7b7f6))
* zfs storage migration ([37d7fb0](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/37d7fb09f2e76fa4ea5b40377777a19e8832f09e))


### Bug Fixes

* parametes attributes ([820cb7e](https://github.com/sergelogvinov/proxmox-csi-plugin/commit/820cb7ea11e09d1d8c7c6feff176350b20135f62))

## [v0.9.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.8.2...v0.9.0) (2025-01-01)

Welcome to the v0.9.0 release of Proxmox CSI Plugin!

### Bug Fixes

- volume size (b08a592)

### Features

- minimal chunk size (898f6e7)

### Miscellaneous

- release v0.9.0 (1555d55)
- bump deps (a30235b)
- bump deps (db61132)
- bump deps (0695c22)
- bump deps (2351ca2)
- release v0.8.2 (0cd72b0)
- **chart:** update csi sidecar (d3b2b84)


## [v0.8.2](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.8.1...v0.8.2) (2024-09-28)

Welcome to the v0.8.2 release of Proxmox CSI Plugin!

### Bug Fixes

- log sanitizer (474e734)

### Miscellaneous

- release v0.8.2 (0274c03)


## [v0.8.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.8.0...v0.8.1) (2024-09-24)

Welcome to the v0.8.1 release of Proxmox CSI Plugin!

### Bug Fixes

- release please (593f605)
- goreleaser (4e0e87a)

### Miscellaneous

- release v0.8.1 (3f8bd85)


## [v0.8.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.7.0...v0.8.0) (2024-09-23)

Welcome to the v0.8.0 release of Proxmox CSI Plugin!

### Bug Fixes

- check rbac permission (57a6b0d)
- helm chart metrics option (e5ef1b1)
- allow nfs shared storages (04cfb97)
- helm chart podAnnotation (b935d88)

### Features

- expose metrics (4bbe65d)
- add unsafe env (36fa532)

### Miscellaneous

- release v0.8.0 (589de9c)
- bump deps (9a0161b)
- bump deps (3c3c122)
- bump deps (c5769c1)
- **chart:** update readme (c76555a)


## [v0.7.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.6.1...v0.7.0) (2024-06-14)

Welcome to the v0.7.0 release of Proxmox CSI Plugin!

### Bug Fixes

- implement structured logging (cb5fb4e)
- pv force migration (8ecf990)

### Features

- wait volume to be detached (3683d96)
- swap pv in already created pvc (76c899e)

### Miscellaneous

- release v0.7.0 (9424c06)
- release v0.7.0 (7362940)
- bump deps (5bf0677)
- bump deps (89adec9)
- release v0.6.1 (ac1ef92)


## [v0.6.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.6.0...v0.6.1) (2024-04-13)

Welcome to the v0.6.1 release of Proxmox CSI Plugin!

### Bug Fixes

- build release (facdec5)
- release doc (215c366)

### Miscellaneous

- release v0.6.1 (e7dfde2)


## [v0.6.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.5.0...v0.6.0) (2024-04-13)

Welcome to the v0.6.0 release of Proxmox CSI Plugin!

### Bug Fixes

- pvc migration (ddfc362)
- deps update (657ad00)
- cli migration (41b19bd)
- goreleaser (04a40f4)

### Features

- remove udev dependency (1810ec7)
- **chart:** support setting annotations and labels on storageClasses (a5f5add)
- **chart:** add initContainers and hostAliases (769c008)

### Miscellaneous

- release v0.6.0 (0b13bd0)
- bump deps (67dc34c)
- bump deps (2f9f17a)
- **chart:** update sidecar deps (5f16e6b)


## [v0.5.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.4.1...v0.5.0) (2024-02-20)

Welcome to the v0.5.0 release of Proxmox CSI Plugin!

### Bug Fixes

- add delay before unattach device (ff575d1)
- release please (ffad744)
- **chart:** detect safe mounted behavior (5580695)

### Features

- prefer providerID (7dcde72)
- pv/pvc cli helper (d97bc32)
- use release please tool (39c4b22)
- use readonly root (ca00846)
- raw block device (1be660b)
- **chart:** add support to mount a custom CA (9b94627)

### Miscellaneous

- release v0.5.0 (a361ce9)
- bump deps (ac4ddd0)


## [v0.4.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.4.0...v0.4.1) (2024-01-01)

Welcome to the v0.4.1 release of Proxmox CSI Plugin!

### Bug Fixes

- publish shared volumes (a681b2b)
- find zone by region (4eae22d)

### Features

- **chart:** add value to customize kubeletDir (bbb627f)
- **chart:** add allowedTopologies (41cb02a)

### Miscellaneous

- release v0.4.1 (fd8d14f)
- bump deps (2a86bd7)
- bump deps (d8c98ea)
- bump deps (9054282)


## [v0.4.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.3.0...v0.4.0) (2023-10-24)

Welcome to the v0.4.0 release of Proxmox CSI Plugin!

### Bug Fixes

- check volume existence (aba0ca8)
- helm create namespace (364b8be)
- remove nocloud label (74e42b2)

### Features

- mkfs block/inode size options (88f4ebc)
- disk speed limit (c464dab)
- **chart:** make StorageClass parameters/mountOptions configurable (a78e338)

### Miscellaneous

- release v0.4.0 (764b741)
- bump deps (9e5a139)
- bump deps (a243ffb)


## [v0.3.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.2.0...v0.3.0) (2023-09-19)

Welcome to the v0.3.0 release of Proxmox CSI Plugin!

### Features

- storage encryption (26c1928)
- volume capability (1088dbb)
- regional block devices (c7d1541)

### Miscellaneous

- release v0.3.0 (324ad91)
- bump deps (5f5d781)
- bump actions/checkout from 3 to 4 (f75bfff)
- bump sigstore/cosign-installer from 3.1.1 to 3.1.2 (51419d3)
- bump deps (ae63a06)
- bump deps (4ceef77)


## [v0.2.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.1.1...v0.2.0) (2023-08-07)

Welcome to the v0.2.0 release of Proxmox CSI Plugin!

### Bug Fixes

- skip lxc containers on resize process (a24d24e)
- helm liveness context (e1ed889)
- detach volume error (dc128d1)
- kubectl apply in readme (bc2f88b)

### Features

- noatime flag for ssd (cd4f3f7)
- cosign images (5e13f3f)
- pin version (e81d8e3)
- helm oci release (c438712)
- drop node capabilities (927f664)
- trim filesystem (dc7dbbd)

### Miscellaneous

- release v0.2.0 (6a2d98a)
- bump actions versions (b477132)
- bump deps (f6d726c)
- bump deps (ecea2ad)
- bump deps (28f0a72)
- bump deps (f00f057)


## [v0.1.1](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.1.0...v0.1.1) (2023-05-12)

Welcome to the v0.1.1 release of Proxmox CSI Plugin!

### Features

- switch to distroless (ff1c9bf)
- decrease node image (93a04b6)

### Miscellaneous

- release v0.1.1 (429a420)
- bump deps (4e80caf)
- bump deps (be954c9)


## [v0.1.0](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.0.2...v0.1.0) (2023-05-04)

Welcome to the v0.1.0 release of Proxmox CSI Plugin!

### Bug Fixes

- release check (c3bd4e7)

### Miscellaneous

- release v0.1.0 (449bddf)


## [v0.0.2](https://github.com/sergelogvinov/proxmox-csi-plugin/compare/v0.01...v0.0.2) (2023-04-29)

Welcome to the v0.0.2 release of Proxmox CSI Plugin!

### Miscellaneous

- release v0.0.2 (8390a9f)


## v0.01 (2023-04-29)

Welcome to the v0.01 release of Proxmox CSI Plugin!

### Bug Fixes

- raise condition during volume attach (3bf3ef5)
- cluster schema (494a82b)

### Features

- resize pvc (bd2c653)
- node daemon (54dec7d)
- node daemonsets (269c708)
- controller (9f0f7a3)

### Miscellaneous

- release v0.0.1 (56b4297)
