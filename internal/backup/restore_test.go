package backup

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"uniondeploy/internal/spec"
)

func manifestFixture(t *testing.T) (string, Manifest) {
	t.Helper()
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "db.sqlite3"), []byte("SQLite format 3\x00fixture"), 0600)
	entries, _, err := Walk(context.Background(), src, filepath.Join(t.TempDir(), "data"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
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
	return src, Manifest{Version: "union-backup/v1", Method: "stop-and-copy", OperationID: "op-backup", NepodID: n.Metadata.ID, Generation: 1, Image: n.Spec.Container.Image, DataID: n.Spec.Data[0].ID, CapturedAt: time.Now().UTC(), Document: doc, Entries: entries}
}
func TestRestoreManifestValidation(t *testing.T) {
	for _, kind := range []string{"valid", "version", "escape", "duplicate", "missing-db", "missing-parent", "invalid-hash", "unknown-field", "trailing-json", "image-mismatch", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			_, m := manifestFixture(t)
			switch kind {
			case "version":
				m.Version = "union-backup/v2"
			case "escape":
				m.Entries[1].Path = "../db.sqlite3"
			case "duplicate":
				m.Entries = append(m.Entries, m.Entries[1])
			case "missing-db":
				m.Entries = m.Entries[:1]
			case "missing-parent":
				e := m.Entries[1]
				e.Path = "missing/child"
				m.Entries = append(m.Entries, e)
			case "invalid-hash":
				m.Entries[1].SHA256 = "invalid"
			case "image-mismatch":
				m.Image = "invalid"
			}
			raw, _ := json.Marshal(m)
			if kind == "unknown-field" {
				raw = append([]byte(`{"future":true,`), raw[1:]...)
			}
			if kind == "trailing-json" {
				raw = append(raw, []byte(" {}")...)
			}
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "symlink" {
				link := path + ".link"
				os.Symlink(path, link)
				path = link
			}
			_, err := ReadManifest(path)
			if (err == nil) != (kind == "valid") {
				t.Fatal(kind, err)
			}
		})
	}
}
func TestRestoreCopyChecksMetadataAndSpace(t *testing.T) {
	for _, kind := range []string{"valid", "mode", "space", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			src, m := manifestFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			limit := int64(1 << 20)
			switch kind {
			case "mode":
				os.Chmod(filepath.Join(src, "db.sqlite3"), 0644)
			case "space":
				limit = 1
			case "cancel":
				cancel()
			}
			err := CopyVerified(ctx, src, filepath.Join(t.TempDir(), "data"), m, limit)
			expected := map[string]error{"valid": nil, "mode": ErrIntegrity, "space": ErrSpace, "cancel": context.Canceled}[kind]
			if !errors.Is(err, expected) {
				t.Fatal(kind, err)
			}
		})
	}
}
func TestRestoreSQLiteIncludesWAL(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "db.sqlite3")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE users(id TEXT); CREATE TABLE ciphers(id TEXT); CREATE TABLE attachments(id TEXT); INSERT INTO ciphers VALUES('only-in-wal');"); err != nil {
		t.Fatal(err)
	}
	wal, err := os.Stat(path + "-wal")
	if err != nil || wal.Size() == 0 {
		t.Fatal("no WAL fixture", err)
	}
	// No writes happen while copying. Keeping the connection open prevents the
	// last-close checkpoint, so all schema/data here really need WAL replay.
	dst := filepath.Join(t.TempDir(), "data")
	if _, _, err = Walk(context.Background(), src, dst, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err = CheckSQLite(context.Background(), filepath.Join(dst, "db.sqlite3")); err != nil {
		t.Fatal("valid WAL rejected", err)
	}
	restored, err := sql.Open("sqlite", filepath.Join(dst, "db.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var value string
	if err = restored.QueryRow("SELECT id FROM ciphers").Scan(&value); err != nil || value != "only-in-wal" {
		t.Fatal(value, err)
	}
	empty := filepath.Join(t.TempDir(), "db.sqlite3")
	wrong, err := sql.Open("sqlite", empty)
	if err != nil {
		t.Fatal(err)
	}
	wrong.Exec("CREATE TABLE unrelated(id TEXT)")
	wrong.Close()
	if err = CheckSQLite(context.Background(), empty); !errors.Is(err, ErrDatabase) {
		t.Fatal("non-vault database accepted", err)
	}
}
