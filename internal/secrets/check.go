// Package secrets checks references without reading or returning secret values.
package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
)

const MaxSecretBytes = 64 * 1024

var ErrUnavailable = errors.New("secret is missing or unavailable")

type Checker struct{ Directory string }

func (c Checker) Check(ctx context.Context, refs []string) error {
	if err := privatefs.CheckPath(c.Directory, true); err != nil {
		return ErrUnavailable
	}
	for _, ref := range refs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if spec.ValidateID(ref) != nil {
			return ErrUnavailable
		}
		fd, err := unix.Open(filepath.Join(c.Directory, ref), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return ErrUnavailable
		}
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		_ = unix.Close(fd)
		if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0077 != 0 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Size <= 0 || st.Size > MaxSecretBytes {
			return ErrUnavailable
		}
	}
	return nil
}
