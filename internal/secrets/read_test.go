package secrets

import (
	"context"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
)

func TestEnvironmentBoundedPrivateRead(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	c := Checker{Directory: dir}
	ctx := context.Background()
	os.WriteFile(filepath.Join(dir, "good"), []byte("secret value\r\n"), 0600)
	value, err := c.Environment(ctx, "good")
	if err != nil || value != "secret value" {
		t.Fatal("valid secret refused")
	}
	os.WriteFile(filepath.Join(dir, "nul"), []byte("secret\x00value"), 0600)
	os.WriteFile(filepath.Join(dir, "empty"), []byte("\n"), 0600)
	os.WriteFile(filepath.Join(dir, "large"), make([]byte, MaxSecretBytes+1), 0600)
	os.WriteFile(filepath.Join(dir, "public"), []byte("secret"), 0644)
	os.Symlink(filepath.Join(dir, "good"), filepath.Join(dir, "link"))
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nul", "empty", "large", "public", "link", "fifo", "../good", "missing"} {
		value, err := c.Environment(ctx, name)
		if err == nil || value != "" {
			t.Fatalf("unsafe %s", name)
		}
	}
	os.Link(filepath.Join(dir, "good"), filepath.Join(dir, "hard"))
	if value, err := c.Environment(ctx, "good"); err == nil || value != "" {
		t.Fatal("hardlink accepted")
	}
}
