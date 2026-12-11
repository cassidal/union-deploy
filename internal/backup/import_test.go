package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func vaultArchive(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImportVaultVolume(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "fixture.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE users(id INTEGER); CREATE TABLE ciphers(id INTEGER); CREATE TABLE attachments(id INTEGER); INSERT INTO users VALUES (42)")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	input := vaultArchive(t, map[string][]byte{"vaultwarden/docker-compose.yaml": []byte("example"), "vaultwarden/vw-data/db.sqlite3": data, "vaultwarden/vw-data/attachments/example": []byte("attachment")})
	stage := func() string {
		t.Helper()
		d, err := StageVault(ctx, root, "vault", bytes.NewReader(input))
		if err != nil || d != fmt.Sprintf("%x", sha256.Sum256(input)) {
			t.Fatal(d, err)
		}
		return d
	}
	digest := stage()
	stage()
	target := filepath.Join(root, "volume")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ClaimVault(root, "vault", digest, target); err == nil {
		t.Fatal("claimed existing directory")
	}
	target = filepath.Join(root, "fresh-volume")
	if err := ClaimVault(root, "vault", digest, target); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(target, "attachments", "example")
	if v, err := os.ReadFile(file); err != nil || string(v) != "attachment" {
		t.Fatal("missing attachment", err)
	}
	if err := os.WriteFile(file, []byte("new value"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ClaimVault(root, "vault", digest, target); err != nil {
		t.Fatal(err)
	}
	if v, err := os.ReadFile(file); err != nil || string(v) != "new value" {
		t.Fatal("repeat reset volume", err)
	}
	if _, err := os.Stat(filepath.Join(target, "docker-compose.yaml")); !os.IsNotExist(err) {
		t.Fatal("unexpected compose file", err)
	}
	if err := CheckSQLite(ctx, filepath.Join(target, "db.sqlite3")); err != nil {
		t.Fatal(err)
	}
	for label, bad := range map[string][]byte{"crc": input[:len(input)-2], "missing": vaultArchive(t, map[string][]byte{"data/config.json": []byte("{}")}), "database": vaultArchive(t, map[string][]byte{"data/db.sqlite3": []byte("invalid")}), "ambiguous": vaultArchive(t, map[string][]byte{"a/db.sqlite3": data, "b/db.sqlite3": data})} {
		t.Run(label, func(t *testing.T) {
			if _, err := StageVault(ctx, root, "other", bytes.NewReader(bad)); err == nil {
				t.Fatal("accepted invalid archive")
			}
		})
	}
}
