// Package remote owns the pinned restic subprocess and its secret boundary.
package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/process"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
)

const Version = "0.19.1"

var ErrRemote = errors.New("remote_repository_unavailable")
var ErrVersion = errors.New("restic_version_unavailable")

type Runner interface {
	RunCommand(context.Context, process.Command) (process.Result, error)
}
type Client struct {
	Root, Executable string
	Secrets          secrets.Checker
	Runner           Runner
}
type Session struct {
	client             *Client
	spec               spec.BackupDestinationSpec
	directory          string
	environment, args  []string
	ca                 []byte
	username, password string
}

func (c *Client) Open(ctx context.Context, s spec.BackupDestinationSpec) (*Session, error) {
	result, err := c.Runner.RunCommand(ctx, process.Command{Executable: c.Executable, Args: []string{"version"}})
	if err != nil || !strings.HasPrefix(string(result.Stdout), "restic "+Version+" ") {
		return nil, ErrVersion
	}
	values := []string{}
	for _, ref := range []string{s.CACertSecret, s.UsernameSecret, s.PasswordSecret, s.RepositoryKeySecret} {
		v, err := c.Secrets.Environment(ctx, ref)
		if err != nil {
			return nil, secrets.ErrUnavailable
		}
		values = append(values, v)
	}
	if strings.ContainsAny(values[1], ":\r\n") || strings.ContainsAny(values[2], "\r\n") || strings.ContainsAny(values[3], "\r\n") {
		return nil, secrets.ErrUnavailable
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(values[0])) {
		return nil, secrets.ErrUnavailable
	}
	base := filepath.Join(c.Root, "remote-work")
	if err = privatefs.Directory(base); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(base, "credentials-")
	if err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, "ca.pem"), []byte(values[0]), 0600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &Session{client: c, spec: s, directory: dir, ca: []byte(values[0]), username: values[1], password: values[2],
		environment: []string{"RESTIC_REST_USERNAME=" + values[1], "RESTIC_REST_PASSWORD=" + values[2], "RESTIC_PASSWORD=" + values[3], "HOME=" + dir, "TMPDIR=" + dir},
		args:        []string{"--repo", "rest:" + s.URL + "/", "--cacert", filepath.Join(dir, "ca.pem"), "--no-cache", "--json", "--retry-lock", "5s", "-o", "rest.connections=2"}}, nil
}
func (s *Session) Close() { os.RemoveAll(s.directory) }
func (s *Session) run(ctx context.Context, dir string, limit int, args ...string) ([]byte, error) {
	all := append(append([]string{}, s.args...), args...)
	result, err := s.client.Runner.RunCommand(ctx, process.Command{Executable: s.client.Executable, Args: all, Directory: dir, Environment: s.environment, OutputLimit: limit})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || result.Truncated {
		return nil, ErrRemote
	}
	return result.Stdout, nil
}
func (s *Session) configExists(ctx context.Context) (bool, error) {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(s.ca)
	tr := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool}, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", s.spec.URL+"/config", nil)
	if err != nil {
		return false, ErrRemote
	}
	req.SetBasicAuth(s.username, s.password)
	response, err := client.Do(req)
	if err != nil {
		return false, ErrRemote
	}
	defer response.Body.Close()
	io.Copy(io.Discard, io.LimitReader(response.Body, 65536))
	if response.StatusCode == 404 {
		return false, nil
	}
	if response.StatusCode != 200 {
		return false, ErrRemote
	}
	return true, nil
}
func (s *Session) Repository(ctx context.Context, initialize bool) (string, error) {
	exists, err := s.configExists(ctx)
	if err != nil {
		return "", err
	}
	if !exists && !initialize {
		return "", ErrRemote
	}
	if initialize {
		if !exists {
			if _, err = s.run(ctx, "", 65536, "init", "--repository-version", "2"); err != nil {
				return "", err
			}
		}
	}
	raw, err := s.run(ctx, "", 65536, "--no-lock", "cat", "config")
	if err != nil {
		return "", err
	}
	var config struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	if json.Unmarshal(raw, &config) != nil || !spec.ValidSHA256(config.ID) || config.Version != 2 {
		return "", ErrRemote
	}
	return config.ID, nil
}

type Snapshot struct {
	Time     time.Time `json:"time"`
	ID       string    `json:"id"`
	Tags     []string  `json:"tags"`
	Hostname string    `json:"hostname"`
}

func (s *Session) Snapshots(ctx context.Context, tag string) ([]Snapshot, error) {
	raw, err := s.run(ctx, "", 8<<20, "--no-lock", "snapshots", "--tag", tag)
	if err != nil {
		return nil, err
	}
	var snapshots []Snapshot
	if json.Unmarshal(raw, &snapshots) != nil || len(snapshots) > 10000 {
		return nil, ErrRemote
	}
	for _, snapshot := range snapshots {
		if !spec.ValidSHA256(snapshot.ID) {
			return nil, ErrRemote
		}
	}
	return snapshots, nil
}
func (s *Session) Upload(ctx context.Context, source, owner, tag string, captured time.Time, scope ...string) (string, error) {
	args := []string{"backup", "--force", "--host", owner, "--tag", tag, "--time", captured.UTC().Format("2006-01-02 15:04:05")}
	for _, value := range scope {
		args = append(args, "--tag", value)
	}
	args = append(args, ".")
	raw, err := s.run(ctx, source, 4<<20, args...)
	if err != nil {
		return "", err
	}
	var id string
	for _, line := range strings.Split(string(raw), "\n") {
		var event struct {
			Type       string `json:"message_type"`
			SnapshotID string `json:"snapshot_id"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.Type == "summary" {
			id = event.SnapshotID
		}
	}
	if !spec.ValidSHA256(id) {
		return "", ErrRemote
	}
	return id, nil
}
func (s *Session) Fetch(ctx context.Context, id, target string) error {
	if !spec.ValidSHA256(id) {
		return ErrRemote
	}
	// Inspect the tree before dumping. Partial snapshots lacking a manifest must
	// be classified as invalid data, so they cannot poison a later retry.
	inventory, err := s.run(ctx, "", 64<<20, "--no-lock", "ls", id)
	if err != nil {
		return err
	}
	found := false
	for _, line := range strings.Split(string(inventory), "\n") {
		var node struct {
			Path string
			Type string
			Size int64
		}
		if json.Unmarshal([]byte(line), &node) == nil && node.Path == "/manifest.json" {
			if node.Type != "file" || node.Size > backup.MaxManifestBytes || node.Size <= 0 {
				return backup.ErrIntegrity
			}
			found = true
		}
	}
	if !found {
		return backup.ErrIntegrity
	}
	// Dump the manifest to estimate the required disk space before restore.
	raw, err := s.run(ctx, "", backup.MaxManifestBytes, "--no-lock", "dump", id, "/manifest.json")
	if err != nil {
		return err
	}
	manifestFile := filepath.Join(s.directory, "manifest.json")
	if err = os.WriteFile(manifestFile, raw, 0600); err != nil {
		return err
	}
	m, err := backup.ReadManifest(manifestFile)
	if err != nil {
		return err
	}
	if err = checkInventory(inventory, m, int64(len(raw))); err != nil {
		return err
	}
	free, err := backup.Available(filepath.Dir(target))
	if err != nil {
		return err
	}
	budget := free - backup.ReserveBytes
	for _, e := range append(append([]backup.Entry{}, m.Entries...), m.RecoveryEntries...) {
		if e.Size > budget {
			return backup.ErrSpace
		}
		budget -= e.Size
	}
	if budget < 0 {
		return backup.ErrSpace
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		return ErrRemote
	}
	// Restic verifies encrypted blobs; CopyVerified below checks our complete
	// manifest, metadata and application identity before the data can be used.
	if _, err = s.run(ctx, "", 4<<20, "--no-lock", "restore", id, "--target", target, "--verify"); err != nil {
		return err
	}
	restored, err := backup.ReadManifest(filepath.Join(target, "manifest.json"))
	if err != nil {
		return err
	}
	before, _ := json.Marshal(m)
	after, _ := json.Marshal(restored)
	if string(before) != string(after) {
		return backup.ErrIntegrity
	}
	if err = backup.VerifyRecovery(ctx, target, m); err != nil {
		return err
	}
	return backup.CopyVerified(ctx, filepath.Join(target, "data"), "", m, free-backup.ReserveBytes)
}

// Validate the entire tree before extraction, not just after writing to disk.
// A malicious/newer snapshot cannot smuggle extra large files or symlinks past
// the manifest's size budget.
func checkInventory(raw []byte, m backup.Manifest, manifestSize int64) error {
	type item struct {
		Type        string `json:"type"`
		Path        string `json:"path"`
		Size        int64  `json:"size"`
		MessageType string `json:"message_type"`
	}
	expected := map[string]item{"/manifest.json": {Type: "file", Size: manifestSize}}
	for _, e := range m.Entries {
		p := "/data"
		if e.Path != "." {
			p += "/" + e.Path
		}
		kind := "file"
		if e.Directory {
			kind = "dir"
		}
		expected[p] = item{Type: kind, Size: e.Size}
	}
	for _, e := range m.RecoveryEntries {
		p := "/recovery"
		if e.Path != "." {
			p += "/" + e.Path
		}
		kind := "file"
		if e.Directory {
			kind = "dir"
		}
		expected[p] = item{Type: kind, Size: e.Size}
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		var node item
		if json.Unmarshal([]byte(line), &node) != nil {
			return backup.ErrIntegrity
		}
		if node.MessageType == "snapshot" {
			continue
		}
		want, ok := expected[node.Path]
		if !ok || seen[node.Path] || node.Type != want.Type || node.Type == "file" && node.Size != want.Size {
			return backup.ErrIntegrity
		}
		seen[node.Path] = true
	}
	if len(seen) != len(expected) {
		return backup.ErrIntegrity
	}
	return nil
}

// Run only during agent startup, before workers are allowed to launch restic.
func CleanupCredentials(root string) error {
	base := filepath.Join(root, "remote-work")
	if _, err := os.Lstat(base); os.IsNotExist(err) {
		return nil
	}
	if err := privatefs.CheckPath(base, true); err != nil {
		return err
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	dir, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer dir.Close()
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "credentials-") {
			if err = dir.RemoveAll(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}
