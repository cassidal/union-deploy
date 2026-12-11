package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/process"
	"uniondeploy/internal/repository"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
)

func resticExecutable(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("../../bin/tools/restic-" + runtime.GOOS + "_" + runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); err != nil {
		t.Skip("pinned restic test binary not installed")
	}
	return path
}
func remoteFixture(t *testing.T, http2 ...bool) (*Client, spec.BackupDestinationSpec, *httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	os.Chmod(root, 0700)
	secretDir := filepath.Join(root, "secrets")
	os.Mkdir(secretDir, 0700)
	data := filepath.Join(root, "repository")
	os.Mkdir(data, 0700)
	password, err := bcrypt.GenerateFromPassword([]byte("fixture-http-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(root, "auth")
	os.WriteFile(auth, append([]byte("writer:"), password...), 0600)
	handler, err := repository.Handler("vault", data, auth, 100<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(http2) > 0 && http2[0] {
		next := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 1 {
				t.Errorf("expected independent HTTP/1 connections, got %s", r.Proto)
			}
			next.ServeHTTP(w, r)
		})
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config = repository.HTTPServer(handler)
	server.TLS = server.Config.TLSConfig
	// Even if the fixture allows HTTP/2, production ALPN restricts the receiver.
	server.EnableHTTP2 = len(http2) > 0 && http2[0]
	server.StartTLS()
	t.Cleanup(server.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for name, value := range map[string][]byte{"ca": cert, "username": []byte("writer"), "password": []byte("fixture-http-password"), "key": []byte("fixture-repository-encryption-key")} {
		if err = os.WriteFile(filepath.Join(secretDir, name), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manager := process.New(100 * time.Millisecond)
	t.Cleanup(func() { manager.Shutdown(context.Background()) })
	c := &Client{Root: root, Executable: resticExecutable(t), Secrets: secrets.Checker{Directory: secretDir}, Runner: manager}
	return c, spec.BackupDestinationSpec{URL: server.URL + "/vault", CACertSecret: "ca", UsernameSecret: "username", PasswordSecret: "password", RepositoryKeySecret: "key"}, server, data
}
func snapshotFixture(t *testing.T) string {
	t.Helper()
	source := t.TempDir()
	data := filepath.Join(source, "data")
	os.Mkdir(data, 0700)
	os.WriteFile(filepath.Join(data, "db.sqlite3"), []byte("SQLite format 3\x00opaque-fixture"), 0600)
	os.Mkdir(filepath.Join(data, "attachments"), 0700)
	os.WriteFile(filepath.Join(data, "attachments", "file"), []byte("attachment fixture"), 0600)
	raw, err := os.ReadFile("../../examples/vaultwarden-local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resource, err := spec.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	n := resource.(*spec.Nepod)
	doc, _ := json.Marshal(n)
	entries, _, err := backup.Walk(context.Background(), data, filepath.Join(t.TempDir(), "copy"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	m := backup.Manifest{Version: "union-backup/v1", Method: "stop-and-copy", OperationID: "op-source", NepodID: n.Metadata.ID, Generation: 1, Image: n.Spec.Container.Image, DataID: n.Spec.Data[0].ID, CapturedAt: time.Now().UTC(), Document: doc, Entries: entries}
	if err = backup.WriteManifest(filepath.Join(source, "manifest.json"), m); err != nil {
		t.Fatal(err)
	}
	return source
}
func TestRealResticTLSUploadFetchAndAuthentication(t *testing.T) {
	resticExecutable(t)
	c, d, _, repositoryPath := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	session, err := c.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	id, err := session.Repository(ctx, true)
	if err != nil {
		t.Fatal("init", err)
	}
	again, err := session.Repository(ctx, false)
	if err != nil || id != again {
		t.Fatal("identity", err)
	}
	source := snapshotFixture(t)
	snapshot, err := session.Upload(ctx, source, "test-owner", "test-delivery", time.Now())
	if err != nil {
		t.Fatal("upload", err)
	}
	listed, err := session.Snapshots(ctx, "test-delivery")
	if err != nil || len(listed) != 1 || listed[0].ID != snapshot {
		t.Fatal("list", listed, err)
	}
	target := filepath.Join(t.TempDir(), "fetched")
	if err = session.Fetch(ctx, snapshot, target); err != nil {
		t.Fatal("fetch", err)
	}
	bytes, err := os.ReadFile(filepath.Join(target, "data", "attachments", "file"))
	if err != nil || string(bytes) != "attachment fixture" {
		t.Fatal("attachment", err)
	}
	if _, err = os.Stat(filepath.Join(repositoryPath, "vault", "snapshots", snapshot)); err != nil {
		t.Fatal(err)
	}
	// Wrong encryption password must not initialize or replace an existing repo.
	os.WriteFile(filepath.Join(c.Secrets.Directory, "key"), []byte("wrong-key"), 0600)
	bad, err := c.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	if _, err = bad.Repository(ctx, true); err == nil {
		t.Fatal("wrong key accepted")
	}
	os.WriteFile(filepath.Join(c.Secrets.Directory, "password"), []byte("wrong-password"), 0600)
	badAuth, err := c.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer badAuth.Close()
	if _, err = badAuth.Repository(ctx, true); err == nil {
		t.Fatal("wrong credentials accepted")
	}
	if original, err := session.Repository(ctx, false); err != nil || original != id {
		t.Fatal("repository changed", err)
	}
}

func TestRealResticRejectsUnexpectedFilesAndIncompleteSnapshot(t *testing.T) {
	c, d, _, _ := remoteFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := c.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Repository(ctx, true); err != nil {
		t.Fatal(err)
	}
	source := snapshotFixture(t)
	// An unlisted symlink must be rejected before any restore files are created.
	if err = os.Symlink("/etc/passwd", filepath.Join(source, "data", "unexpected")); err != nil {
		t.Fatal(err)
	}
	id, err := s.Upload(ctx, source, "fixture", "unexpected", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "download")
	if err = s.Fetch(ctx, id, target); !errors.Is(err, backup.ErrIntegrity) {
		t.Fatal("unexpected tree accepted", err)
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("snapshot extracted before validation")
	}
	os.Remove(filepath.Join(source, "data", "unexpected"))
	os.Remove(filepath.Join(source, "manifest.json"))
	id, err = s.Upload(ctx, source, "fixture", "incomplete", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Fetch(ctx, id, target); !errors.Is(err, backup.ErrIntegrity) {
		t.Fatal("incomplete snapshot not classified as invalid", err)
	}
}

func TestLargeArchiveUsesIndependentHTTP1Connections(t *testing.T) {
	c, d, _, _ := remoteFixture(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := c.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if _, err = session.Repository(ctx, true); err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	f, err := os.Create(filepath.Join(source, "archive"))
	if err != nil {
		t.Fatal(err)
	}
	block := make([]byte, 1<<20)
	for i := 0; i < 40; i++ {
		if _, err = rand.Read(block); err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(block); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	if _, err = session.Upload(ctx, source, "fixture", "large-http2", time.Now()); err != nil {
		t.Fatal("large upload failed", err)
	}
}
