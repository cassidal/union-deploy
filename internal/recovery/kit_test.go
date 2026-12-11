package recovery

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/spec"
)

func exampleKit() Kit {
	return Kit{Version: "union-recovery/v1", CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), Owner: strings.Repeat("a", 32), NepodID: "vault", Destinations: []Destination{{ID: "backup-b", Generation: 1, RepositoryID: strings.Repeat("b", 64), Spec: spec.BackupDestinationSpec{URL: "https://127.0.0.1:18443/vault", CACertSecret: "ca", UsernameSecret: "user", PasswordSecret: "password", RepositoryKeySecret: "key"}, Secrets: map[string]string{"ca": "cert", "user": "writer", "password": "secret-http-value", "key": "secret-key-value"}}}}
}
func TestKitEncryptionAndAuthentication(t *testing.T) {
	public, private, err := Keygen()
	if err != nil {
		t.Fatal(err)
	}
	k := exampleKit()
	if _, err := Seal(k, make([]byte, 32)); err == nil {
		t.Fatal("low order recipient accepted")
	}
	sealed, err := Seal(k, public)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(sealed)
	for _, v := range []string{"secret-http-value", "secret-key-value", "18443", "backup-b"} {
		if bytes.Contains(raw, []byte(v)) {
			t.Fatal("plaintext leaked")
		}
	}
	restored, err := Open(sealed, public, private)
	if err != nil || restored.Destinations[0].Secrets["key"] != "secret-key-value" {
		t.Fatal(err)
	}
	p, s, _ := Keygen()
	if _, err = Open(sealed, p, s); err == nil {
		t.Fatal("wrong recipient accepted")
	}
	changed := sealed
	changed.Ciphertext = append([]byte{}, sealed.Ciphertext...)
	changed.Ciphertext[20] ^= 1
	if _, err = Open(changed, public, private); err == nil {
		t.Fatal("tampered kit accepted")
	}
	changed = sealed
	changed.Version = "other"
	if _, err = Open(changed, public, private); err == nil {
		t.Fatal("wrong version accepted")
	}
	k.Destinations[0].Spec.URL = "http://insecure/vault"
	changed, _ = Seal(k, public)
	if _, err = Open(changed, public, private); err == nil {
		t.Fatal("invalid destination accepted")
	}
}
func TestPrivateFilesNeverOverwrite(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	file := filepath.Join(dir, "kit")
	if err := WriteNew(file, map[string]int{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if err := WriteNew(file, map[string]int{"a": 2}); err == nil {
		t.Fatal("overwrote kit")
	}
	info, _ := os.Stat(file)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	os.Chmod(file, 0644)
	var value map[string]int
	if Read(file, &value) == nil {
		t.Fatal("read public private file")
	}
	link := filepath.Join(dir, "link")
	os.Symlink(file, link)
	if Read(link, &value) == nil {
		t.Fatal("followed symlink")
	}
}
