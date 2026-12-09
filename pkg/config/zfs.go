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

package config

// ZFSConfig enables native ZFS snapshots: zfs commands run over SSH as an unprivileged
// user with delegated permissions (zfs allow). See docs/zfs/design.md.
type ZFSConfig struct {
	// Storages lists the zfspool storages that use native snapshots. Other storages keep
	// the copy-based behavior and are never touched over SSH.
	Storages []string `yaml:"storages,omitempty"`
	// SSHUser is the user with delegated ZFS permissions on the Proxmox nodes.
	SSHUser string `yaml:"sshUser,omitempty"`
	// SSHKeyFile is the path to its private key; SSHKey is the key inline.
	SSHKeyFile string `yaml:"sshKeyFile,omitempty"`
	SSHKey     string `yaml:"sshKey,omitempty"`
	// SSHPort defaults to 22.
	SSHPort int `yaml:"sshPort,omitempty"`
	// KnownHostsFile verifies the nodes' host keys; InsecureIgnoreHostKey opts out.
	KnownHostsFile        string `yaml:"knownHostsFile,omitempty"`
	InsecureIgnoreHostKey bool   `yaml:"insecureIgnoreHostKey,omitempty"`
	// NodeHosts maps "<region>/<node>" or "<node>" to an SSH address. A node without an
	// entry is reached by its node name: map it when that name does not resolve.
	NodeHosts map[string]string `yaml:"nodeHosts,omitempty"`
}
