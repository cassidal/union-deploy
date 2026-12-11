package secrets

import (
	"context"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
)

func TestSecretFileAdmission(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	c := Checker{Directory: dir}
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("test-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(context.Background(), []string{"good"}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "empty"), nil, 0600)
	os.WriteFile(filepath.Join(dir, "public"), []byte("test"), 0644)
	os.WriteFile(filepath.Join(dir, "large"), make([]byte, MaxSecretBytes+1), 0600)
	os.Symlink(good, filepath.Join(dir, "link"))
	os.Mkdir(filepath.Join(dir, "directory"), 0700)
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"missing", "empty", "public", "large", "link", "directory", "fifo", "../good"} {
		if err := c.Check(context.Background(), []string{id}); err == nil {
			t.Fatalf("unsafe secret accepted: %s", id)
		}
	}
	if err := os.Link(good, filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(context.Background(), []string{"good"}); err == nil {
		t.Fatal("hardlink accepted")
	}
}
