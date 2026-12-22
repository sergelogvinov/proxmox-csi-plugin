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

package zfs

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestValidateDatasetAndSnapName(t *testing.T) {
	require.NoError(t, validateDataset("rpool/data/vm-9999-pvc-1234"))
	require.NoError(t, validateSnapName("snapshot-5678"))

	assert.Error(t, validateDataset("rpool/data; rm -rf /"))
	assert.Error(t, validateDataset("rpool/../etc"))
	assert.Error(t, validateDataset("rpool/data@snap"))
	assert.Error(t, validateSnapName("snap;id"))
	assert.Error(t, validateSnapName("snap/sub"))
}

func TestNewSSHClientValidation(t *testing.T) {
	_, err := NewSSHClient(Config{})
	assert.Error(t, err)

	_, err = NewSSHClient(Config{User: "csi-zfs"})
	assert.Error(t, err)

	_, err = NewSSHClient(Config{User: "csi-zfs", Key: "not-a-key"})
	assert.Error(t, err)
}

func TestNewSSHClientHostKeys(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	block, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)

	key := string(pem.EncodeToMemory(block))

	_, err = NewSSHClient(Config{User: "csi-zfs", Key: key})
	assert.ErrorContains(t, err, "knownHostsFile is required")

	_, err = NewSSHClient(Config{User: "csi-zfs", Key: key, InsecureIgnoreHostKey: true})
	assert.NoError(t, err)

	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(knownHosts, []byte("pve-1 "+string(ssh.MarshalAuthorizedKey(mustPublicKey(t, priv)))), 0o600))

	_, err = NewSSHClient(Config{User: "csi-zfs", Key: key, KnownHostsFile: knownHosts})
	assert.NoError(t, err)
}

func mustPublicKey(t *testing.T, priv ed25519.PrivateKey) ssh.PublicKey {
	t.Helper()

	pub, err := ssh.NewPublicKey(priv.Public())
	require.NoError(t, err)

	return pub
}

func TestKnownHostKeyTypes(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	line := string(ssh.MarshalAuthorizedKey(mustPublicKey(t, priv)))
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(knownHosts, []byte("# comment\n10.0.0.1 "+line+"[10.0.0.2]:2222 "+line+
		"@revoked 10.0.0.3 "+line+"@cert-authority *.example.com "+line), 0o600))

	types, ca, err := knownHostKeyTypes(knownHosts)
	require.NoError(t, err)
	assert.Equal(t, []string{ssh.KeyAlgoED25519}, types["10.0.0.1"])
	assert.Equal(t, []string{ssh.KeyAlgoED25519}, types["[10.0.0.2]:2222"])
	assert.Nil(t, types["10.0.0.3"], "revoked entries pin nothing")
	assert.Equal(t, []string{"*.example.com"}, ca)
	assert.Equal(t, []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}, hostKeyAlgorithms(ssh.KeyAlgoRSA))

	// A CA entry only frees the hosts it matches; the others keep their pins.
	c := &SSHClient{hostKeyTypes: types, caHosts: ca}
	assert.Equal(t, []string{ssh.KeyAlgoED25519}, c.hostKeyAlgorithmsFor("10.0.0.1:22"))
	assert.Nil(t, c.hostKeyAlgorithmsFor("pve-1.example.com:22"))
}
