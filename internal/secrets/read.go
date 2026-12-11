package secrets

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
)

// Environment reads a secret only when creating/comparing a container. Values
// must never be persisted in operation journals, API responses or diagnostics.
func (c Checker) Environment(ctx context.Context, ref string) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if spec.ValidateID(ref) != nil || privatefs.CheckPath(c.Directory, true) != nil {
		return "", ErrUnavailable
	}
	fd, err := unix.Open(filepath.Join(c.Directory, ref), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return "", ErrUnavailable
	}
	f := os.NewFile(uintptr(fd), ref)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0077 != 0 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size <= 0 || st.Size > MaxSecretBytes {
		return "", ErrUnavailable
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxSecretBytes+1))
	if err != nil || len(b) > MaxSecretBytes {
		return "", ErrUnavailable
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if value == "" || strings.ContainsRune(value, 0) {
		return "", ErrUnavailable
	}
	return value, nil
}
