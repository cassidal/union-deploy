package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCopyPreservesAllFilesMetadataAndHashes(t *testing.T) {
	src := t.TempDir()
	os.Chmod(src, 0700)
	os.Mkdir(filepath.Join(src, "attachments"), 0750)
	files := map[string][]byte{"db.sqlite3": []byte("SQLite format 3\x00fixture"), "db.sqlite3-wal": []byte("wal"), "db.sqlite3-shm": []byte("shm"), "attachments/blob": {0, 1, 2, 255}, "rsa_key.pem": []byte("key"), "config.json": []byte(`{"domain":"fixture"}`)}
	stamp := time.Unix(1700000000, 0)
	for name, b := range files {
		p := filepath.Join(src, name)
		os.WriteFile(p, b, 0640)
		os.Chtimes(p, stamp, stamp)
	}
	dst := filepath.Join(t.TempDir(), "data")
	entries, size, err := Walk(context.Background(), src, dst, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(files)+2 || size == 0 {
		t.Fatal("missing entries")
	}
	for _, e := range entries {
		if e.Directory {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dst, e.Path))
		if err != nil || !bytes.Equal(b, files[e.Path]) {
			t.Fatal("content changed", err)
		}
		hash := sha256.Sum256(b)
		if e.SHA256 != hex.EncodeToString(hash[:]) {
			t.Fatal("hash mismatch")
		}
		info, _ := os.Stat(filepath.Join(dst, e.Path))
		if info.Mode().Perm() != 0640 || !info.ModTime().Equal(stamp) {
			t.Fatal("metadata lost")
		}
	}
}
func TestCopyRefusesUnsafeFilesAndInsufficientSpace(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "fifo", "space", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			src := t.TempDir()
			os.WriteFile(filepath.Join(src, "data"), []byte("fixture"), 0600)
			limit := int64(1000)
			ctx := context.Background()
			switch kind {
			case "symlink":
				os.Symlink("/etc/passwd", filepath.Join(src, "bad"))
			case "hardlink":
				os.Link(filepath.Join(src, "data"), filepath.Join(src, "bad"))
			case "fifo":
				if err := unix.Mkfifo(filepath.Join(src, "bad"), 0600); err != nil {
					t.Fatal(err)
				}
			case "space":
				limit = 1
			case "cancel":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			_, _, err := Walk(ctx, src, filepath.Join(t.TempDir(), "data"), limit)
			if err == nil {
				t.Fatal("unsafe copy accepted")
			}
			if kind == "space" && !errors.Is(err, ErrSpace) {
				t.Fatal(err)
			}
		})
	}
}
