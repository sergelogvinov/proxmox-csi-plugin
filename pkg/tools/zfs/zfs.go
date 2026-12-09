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

// Package zfs provides native ZFS snapshot and clone operations over SSH
// using delegated ZFS permissions (`zfs allow`).
//
// A dataset with snapshots is never destroyed: the controller marks it retired
// (user property RetiredProperty) and destroys it once its last snapshot is gone,
// so snapshots outlive their source volume and keep their names (no promote).
package zfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	defaultSSHPort = 22

	// RetiredProperty marks a dataset whose volume was deleted while it still had
	// snapshots. It is destroyed once it has none left.
	RetiredProperty = "proxmox-csi:retired"
)

var (
	datasetRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:-]*$`)
	snapNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]*$`)
)

// Client defines the ZFS operations needed by the CSI controller.
type Client interface {
	SnapshotExists(ctx context.Context, host, dataset, snap string) (bool, error)
	CreateSnapshot(ctx context.Context, host, dataset, snap string) error
	CloneSnapshot(ctx context.Context, host, srcDataset, snap, destDataset string) error
	DestroySnapshot(ctx context.Context, host, dataset, snap string) error
	SnapshotInfo(ctx context.Context, host, dataset, snap string) (int64, time.Time, error)
	HasSnapshots(ctx context.Context, host, dataset string) (bool, error)
	RetiredDatasets(ctx context.Context, host, pool string) ([]string, error)
	Retire(ctx context.Context, host, dataset string) error
	IsRetired(ctx context.Context, host, dataset string) (bool, error)
	DestroyRetired(ctx context.Context, host, dataset string) (bool, string, error)
}

// Config configures the SSH-based ZFS client.
type Config struct {
	User    string
	Key     string
	KeyFile string
	Port    int
	Timeout time.Duration
	// KnownHostsFile verifies the hosts' SSH keys. Required unless InsecureIgnoreHostKey.
	KnownHostsFile        string
	InsecureIgnoreHostKey bool
}

// SSHClient executes delegated `zfs` commands over SSH.
type SSHClient struct {
	user           string
	port           int
	signer         ssh.Signer
	timeout        time.Duration
	hostKeyChecker ssh.HostKeyCallback
	// hostKeyTypes lists the key types known_hosts holds per host ("host:port"): the
	// handshake must offer only those, or the server may present another type.
	hostKeyTypes map[string][]string
	// caHosts are the known_hosts host patterns of @cert-authority entries: hosts
	// matching one are offered the default algorithms (certificates included).
	caHosts []string
}

// NewSSHClient constructs a ZFS SSH client from Config.
func NewSSHClient(cfg Config) (*SSHClient, error) {
	if cfg.User == "" {
		return nil, errors.New("zfs ssh user is required")
	}

	var keyBytes []byte

	switch {
	case cfg.Key != "":
		keyBytes = []byte(cfg.Key)
	case cfg.KeyFile != "":
		b, err := os.ReadFile(filepath.Clean(cfg.KeyFile))
		if err != nil {
			return nil, fmt.Errorf("failed to read zfs ssh key file %s: %w", cfg.KeyFile, err)
		}

		keyBytes = b
	default:
		return nil, errors.New("zfs ssh key or keyFile is required")
	}

	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse zfs ssh private key: %w", err)
	}

	var (
		hostKeyChecker ssh.HostKeyCallback
		hostKeyTypes   map[string][]string
		caHosts        []string
	)

	switch {
	case cfg.KnownHostsFile != "":
		if hostKeyChecker, err = knownhosts.New(filepath.Clean(cfg.KnownHostsFile)); err != nil {
			return nil, fmt.Errorf("failed to read zfs ssh known hosts %s: %w", cfg.KnownHostsFile, err)
		}

		if hostKeyTypes, caHosts, err = knownHostKeyTypes(filepath.Clean(cfg.KnownHostsFile)); err != nil {
			return nil, err
		}
	case cfg.InsecureIgnoreHostKey:
		hostKeyChecker = ssh.InsecureIgnoreHostKey() //nolint:gosec // explicit opt-out
	default:
		return nil, errors.New("zfs ssh knownHostsFile is required (or set insecureIgnoreHostKey)")
	}

	port := cfg.Port
	if port <= 0 {
		port = defaultSSHPort
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	return &SSHClient{
		user:           cfg.User,
		port:           port,
		signer:         signer,
		timeout:        timeout,
		hostKeyChecker: hostKeyChecker,
		hostKeyTypes:   hostKeyTypes,
		caHosts:        caHosts,
	}, nil
}

// knownHostKeyTypes reads the key types per host from a known_hosts file, and the host
// patterns of its @cert-authority entries (revoked entries are skipped).
func knownHostKeyTypes(path string) (map[string][]string, []string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read zfs ssh known hosts %s: %w", path, err)
	}

	types := map[string][]string{}

	var caHosts []string

	for len(data) > 0 {
		var (
			marker string
			hosts  []string
			key    ssh.PublicKey
		)

		marker, hosts, key, _, data, err = ssh.ParseKnownHosts(data)
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse zfs ssh known hosts %s: %w", path, err)
		}

		switch marker {
		case "revoked":
		case "cert-authority":
			caHosts = append(caHosts, hosts...)
		default:
			for _, h := range hosts {
				addr := knownhosts.Normalize(h)
				types[addr] = append(types[addr], hostKeyAlgorithms(key.Type())...)
			}
		}
	}

	return types, caHosts, nil
}

// hostKeyAlgorithms returns the handshake algorithms that present a key of this type.
func hostKeyAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256} // no SHA-1 ssh-rsa
	}

	return []string{keyType}
}

func validateDataset(dataset string) error {
	if !datasetRe.MatchString(dataset) || strings.Contains(dataset, "..") {
		return fmt.Errorf("invalid ZFS dataset name: %q", dataset)
	}

	return nil
}

func validateSnapName(snap string) error {
	if !snapNameRe.MatchString(snap) {
		return fmt.Errorf("invalid ZFS snapshot name: %q", snap)
	}

	return nil
}

func validate(dataset string, snap string) error {
	if err := validateDataset(dataset); err != nil {
		return err
	}

	if snap != "" {
		return validateSnapName(snap)
	}

	return nil
}

func notFound(stderr string) bool {
	return strings.Contains(stderr, "dataset does not exist") || strings.Contains(stderr, "could not find any snapshots")
}

// ErrNotFound reports that a dataset or snapshot does not exist.
var ErrNotFound = errors.New("not found")

// IsNotFound reports whether err means the dataset or snapshot does not exist.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// SnapshotExists returns true if <dataset>@<snap> exists.
func (c *SSHClient) SnapshotExists(ctx context.Context, host, dataset, snap string) (bool, error) {
	if err := validate(dataset, snap); err != nil {
		return false, err
	}

	target := dataset + "@" + snap

	_, stderr, err := c.run(ctx, host, "list", "-H", "-t", "snapshot", "-o", "name", target)
	if err != nil {
		if notFound(stderr) {
			return false, nil
		}

		return false, fmt.Errorf("zfs list snapshot %s: %w (%s)", target, err, stderr)
	}

	return true, nil
}

// CreateSnapshot creates a native ZFS snapshot <dataset>@<snap>.
func (c *SSHClient) CreateSnapshot(ctx context.Context, host, dataset, snap string) error {
	if err := validate(dataset, snap); err != nil {
		return err
	}

	target := dataset + "@" + snap

	if _, stderr, err := c.run(ctx, host, "snapshot", target); err != nil {
		return fmt.Errorf("zfs snapshot %s: %w (%s)", target, err, stderr)
	}

	return nil
}

// CloneSnapshot creates a writable zvol <destDataset> cloned from <srcDataset>@<snap>.
func (c *SSHClient) CloneSnapshot(ctx context.Context, host, srcDataset, snap, destDataset string) error {
	if err := validate(srcDataset, snap); err != nil {
		return err
	}

	if err := validateDataset(destDataset); err != nil {
		return err
	}

	src := srcDataset + "@" + snap

	if _, stderr, err := c.run(ctx, host, "clone", src, destDataset); err != nil {
		return fmt.Errorf("zfs clone %s -> %s: %w (%s)", src, destDataset, err, stderr)
	}

	return nil
}

// DestroySnapshot destroys <dataset>@<snap> with deferred destruction (-d):
// existing clones keep working and ZFS removes the snapshot with its last clone.
// A missing snapshot counts as deleted.
func (c *SSHClient) DestroySnapshot(ctx context.Context, host, dataset, snap string) error {
	if err := validate(dataset, snap); err != nil {
		return err
	}

	target := dataset + "@" + snap

	if _, stderr, err := c.run(ctx, host, "destroy", "-d", target); err != nil && !notFound(stderr) {
		return fmt.Errorf("zfs destroy -d %s: %w (%s)", target, err, stderr)
	}

	return nil
}

// SnapshotInfo returns the volsize in bytes and the creation time recorded in <dataset>@<snap>.
func (c *SSHClient) SnapshotInfo(ctx context.Context, host, dataset, snap string) (int64, time.Time, error) {
	if err := validate(dataset, snap); err != nil {
		return 0, time.Time{}, err
	}

	v, err := c.get(ctx, host, "volsize,creation", dataset+"@"+snap)
	if err != nil {
		return 0, time.Time{}, err
	}

	var size, created int64

	if _, err := fmt.Sscan(v, &size, &created); err != nil {
		return 0, time.Time{}, fmt.Errorf("parse zfs volsize,creation %q: %w", v, err)
	}

	return size, time.Unix(created, 0), nil
}

// HasSnapshots reports whether <dataset> has any snapshot, including ones whose
// deferred destruction waits for clones.
func (c *SSHClient) HasSnapshots(ctx context.Context, host, dataset string) (bool, error) {
	if err := validateDataset(dataset); err != nil {
		return false, err
	}

	stdout, stderr, err := c.run(ctx, host, "list", "-H", "-t", "snapshot", "-o", "name", dataset)
	if err != nil {
		if notFound(stderr) {
			return false, nil
		}

		return false, fmt.Errorf("zfs list snapshots %s: %w (%s)", dataset, err, stderr)
	}

	return stdout != "", nil
}

// RetiredDatasets lists the datasets of <pool> marked retired.
func (c *SSHClient) RetiredDatasets(ctx context.Context, host, pool string) ([]string, error) {
	if err := validateDataset(pool); err != nil {
		return nil, err
	}

	stdout, stderr, err := c.run(ctx, host, "get", "-H", "-o", "name,value", "-t", "volume", "-r", RetiredProperty, pool)
	if err != nil {
		return nil, fmt.Errorf("zfs get %s %s: %w (%s)", RetiredProperty, pool, err, stderr)
	}

	var retired []string

	for line := range strings.SplitSeq(stdout, "\n") {
		name, value, _ := strings.Cut(line, "\t")
		if value == "on" && validateDataset(name) == nil {
			retired = append(retired, name)
		}
	}

	return retired, nil
}

// Retire marks <dataset> for destruction once it has no snapshots left.
func (c *SSHClient) Retire(ctx context.Context, host, dataset string) error {
	if err := validateDataset(dataset); err != nil {
		return err
	}

	if _, stderr, err := c.run(ctx, host, "set", RetiredProperty+"=on", dataset); err != nil {
		return fmt.Errorf("zfs set %s %s: %w (%s)", RetiredProperty, dataset, err, stderr)
	}

	return nil
}

// IsRetired reports whether <dataset> is marked retired; a missing dataset is an error
// matching IsNotFound.
func (c *SSHClient) IsRetired(ctx context.Context, host, dataset string) (bool, error) {
	if err := validateDataset(dataset); err != nil {
		return false, err
	}

	v, err := c.get(ctx, host, RetiredProperty, dataset)

	return v == "on", err
}

// DestroyRetired destroys <dataset> if it is retired and has no snapshots or clones
// left (zfs destroy without -r refuses otherwise). Returns whether it is gone, and the
// dataset it was cloned from ("" for none), which its destruction may release.
func (c *SSHClient) DestroyRetired(ctx context.Context, host, dataset string) (bool, string, error) {
	if err := validateDataset(dataset); err != nil {
		return false, "", err
	}

	v, err := c.get(ctx, host, RetiredProperty, dataset)
	if IsNotFound(err) {
		return true, "", nil
	}

	if err != nil || v != "on" {
		return false, "", err
	}

	if has, err := c.HasSnapshots(ctx, host, dataset); err != nil || has {
		return false, "", err
	}

	origin, err := c.get(ctx, host, "origin", dataset)
	if err != nil {
		return false, "", err
	}

	origin, _, _ = strings.Cut(origin, "@")
	if origin == "-" {
		origin = ""
	}

	if _, stderr, err := c.run(ctx, host, "destroy", dataset); err != nil {
		if notFound(stderr) {
			return true, origin, nil
		}

		if strings.Contains(stderr, "has children") || strings.Contains(stderr, "dependent clones") {
			return false, "", nil
		}

		return false, "", fmt.Errorf("zfs destroy %s: %w (%s)", dataset, err, stderr)
	}

	return true, origin, nil
}

func (c *SSHClient) run(ctx context.Context, host string, args ...string) (string, string, error) {
	if host == "" {
		return "", "", errors.New("zfs ssh host is required")
	}

	addr := net.JoinHostPort(host, strconv.Itoa(c.port))
	sshCfg := &ssh.ClientConfig{
		User:              c.user,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(c.signer)},
		HostKeyCallback:   c.hostKeyChecker,
		HostKeyAlgorithms: c.hostKeyAlgorithmsFor(addr),
		Timeout:           c.timeout,
	}

	dialer := net.Dialer{Timeout: c.timeout}

	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", "", fmt.Errorf("ssh dial %s: %w", addr, err)
	}

	// The handshake and session setup are bounded by the timeout and the context;
	// ClientConfig.Timeout only bounds the TCP connect.
	stop := context.AfterFunc(ctx, func() { conn.Close() }) //nolint:errcheck,gosec
	defer stop()

	if err := conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		conn.Close() //nolint:errcheck,gosec

		return "", "", fmt.Errorf("ssh deadline %s: %w", addr, err)
	}

	cConn, chans, reqs, err := ssh.NewClientConn(conn, addr, sshCfg)
	if err != nil {
		conn.Close() //nolint:errcheck,gosec

		return "", "", fmt.Errorf("ssh handshake %s: %w", addr, err)
	}

	client := ssh.NewClient(cConn, chans, reqs)
	defer client.Close() //nolint:errcheck

	sess, err := client.NewSession()
	if err != nil {
		return "", "", fmt.Errorf("ssh session %s: %w", addr, err)
	}
	defer sess.Close() //nolint:errcheck

	// The command itself is bounded by the context only.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return "", "", fmt.Errorf("ssh deadline %s: %w", addr, err)
	}

	var stdout, stderr bytes.Buffer

	sess.Stdout = &stdout
	sess.Stderr = &stderr

	cmd := "zfs " + strings.Join(args, " ")

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(cmd)
	}()

	select {
	case <-ctx.Done():
		sess.Signal(ssh.SIGTERM) //nolint:errcheck,gosec
		client.Close()           //nolint:errcheck,gosec
		<-done                   //nolint:errcheck // the output copies finish before the buffers are read

		return stdout.String(), stderr.String(), ctx.Err()
	case err := <-done:
		return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
	}
}

func (c *SSHClient) get(ctx context.Context, host, prop, target string) (string, error) {
	stdout, stderr, err := c.run(ctx, host, "get", "-Hp", "-o", "value", prop, target)
	if err != nil {
		if notFound(stderr) {
			return "", ErrNotFound
		}

		return "", fmt.Errorf("zfs get %s %s: %w (%s)", prop, target, err, stderr)
	}

	return strings.TrimSpace(stdout), nil
}

// hostKeyAlgorithmsFor returns the algorithms to offer addr: none (the defaults) when an
// @cert-authority pattern matches it, else the key types known_hosts pins for it.
func (c *SSHClient) hostKeyAlgorithmsFor(addr string) []string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}

	for _, pattern := range c.caHosts {
		if ok, err := path.Match(pattern, host); (err == nil && ok) || knownhosts.Normalize(pattern) == knownhosts.Normalize(addr) {
			return nil
		}
	}

	return c.hostKeyTypes[knownhosts.Normalize(addr)]
}
