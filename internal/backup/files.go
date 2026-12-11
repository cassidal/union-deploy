// Package backup creates private, durable local snapshots of stopped data.
package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"uniondeploy/internal/privatefs"
)

const ReserveBytes int64 = 128 << 20
const MaxEntries = 100000

var ErrUnsafe = errors.New("unsafe backup source")
var ErrSpace = errors.New("insufficient backup space")

type Entry struct {
	Path       string    `json:"path"`
	Directory  bool      `json:"directory,omitempty"`
	Size       int64     `json:"size"`
	Mode       uint32    `json:"mode"`
	UID        uint32    `json:"uid"`
	GID        uint32    `json:"gid"`
	ModifiedAt time.Time `json:"modifiedAt"`
	SHA256     string    `json:"sha256,omitempty"`
}

// VolumeManifest stores the declared volume trees under data/<volume ID>.
const VolumeManifest = "union-backup/v3"

type Manifest struct {
	ImageID         string          `json:"imageID,omitempty"`
	RecoveryEntries []Entry         `json:"recoveryEntries,omitempty"`
	Version         string          `json:"version"`
	Method          string          `json:"method"`
	OperationID     string          `json:"operationID"`
	NepodID         string          `json:"nepodID"`
	Generation      uint64          `json:"generation"`
	Image           string          `json:"image"`
	DataID          string          `json:"dataID,omitempty"`
	CapturedAt      time.Time       `json:"dataCapturedAt"`
	Document        json.RawMessage `json:"document"`
	Entries         []Entry         `json:"entries"`
}

func Available(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
func openAt(parent int, name string) (*os.File, unix.Stat_t, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, unix.Stat_t{}, err
	}
	f := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		f.Close()
		return nil, st, err
	}
	if (st.Mode&unix.S_IFMT != unix.S_IFREG && st.Mode&unix.S_IFMT != unix.S_IFDIR) || st.Mode&07000 != 0 || (st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink != 1) {
		f.Close()
		return nil, st, ErrUnsafe
	}
	return f, st, nil
}

// Walk uses openat/O_NOFOLLOW for every component, including files; FIFOs,
// devices, symlinks and hardlinks are refused rather than followed or blocked on.
// Empty destination only counts bytes for the preflight size estimate.
func Walk(ctx context.Context, source, destination string, maxBytes int64) ([]Entry, int64, error) {
	return walk(ctx, source, destination, maxBytes, false)
}
func walk(ctx context.Context, source, destination string, maxBytes int64, hashOnly bool) ([]Entry, int64, error) {
	root, st, err := openAt(unix.AT_FDCWD, source)
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return nil, 0, ErrUnsafe
	}
	entries := []Entry{}
	var total int64
	var visit func(*os.File, unix.Stat_t, string, int) error
	visit = func(f *os.File, stat unix.Stat_t, relative string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 64 || len(entries) >= MaxEntries {
			return ErrUnsafe
		}
		info, err := f.Stat()
		if err != nil {
			return err
		}
		entry := Entry{Path: relative, Directory: info.IsDir(), Mode: uint32(info.Mode().Perm()), UID: stat.Uid, GID: stat.Gid, ModifiedAt: info.ModTime().UTC()}
		index := len(entries)
		entries = append(entries, entry)
		target := ""
		if destination != "" {
			target = filepath.Join(destination, relative)
		}
		if info.IsDir() {
			if target != "" {
				if err := os.Mkdir(target, 0700); err != nil {
					return err
				}
			}
			for {
				children, err := f.ReadDir(128)
				if err != nil && err != io.EOF {
					return err
				}
				for _, child := range children {
					opened, st, err := openAt(int(f.Fd()), child.Name())
					if err != nil {
						return err
					}
					err = visit(opened, st, filepath.Join(relative, child.Name()), depth+1)
					opened.Close()
					if err != nil {
						return err
					}
				}
				if err == io.EOF {
					break
				}
			}
		} else {
			if info.Size() < 0 || info.Size() > maxBytes-total {
				return ErrSpace
			}
			total += info.Size()
			entries[index].Size = info.Size()
			if target != "" || hashOnly {
				var out *os.File
				if target != "" {
					out, err = os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				}
				if err != nil {
					return err
				}
				hash := sha256.New()
				var writer io.Writer = hash
				if out != nil {
					writer = io.MultiWriter(out, hash)
				}
				buf := make([]byte, 128*1024)
				var copied int64
				for {
					if err = ctx.Err(); err != nil {
						break
					}
					var n int
					n, err = f.Read(buf)
					if n > 0 {
						copied += int64(n)
						if copied > info.Size() {
							err = ErrUnsafe
							break
						}
						if _, e := writer.Write(buf[:n]); e != nil {
							err = e
							break
						}
					}
					if err != nil {
						if err == io.EOF {
							err = nil
						}
						break
					}
				}
				if err == nil && copied != info.Size() {
					err = ErrUnsafe
				}
				after, e := f.Stat()
				if err == nil && (e != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime())) {
					err = ErrUnsafe
				}
				if err == nil && out != nil {
					err = out.Sync()
				}
				var closeErr error
				if out != nil {
					closeErr = out.Close()
				}
				if err != nil {
					return err
				}
				if closeErr != nil {
					return closeErr
				}
				entries[index].SHA256 = hex.EncodeToString(hash.Sum(nil))
			}
		}
		if target != "" {
			if err := os.Chown(target, int(stat.Uid), int(stat.Gid)); err != nil {
				return err
			}
			if err := os.Chmod(target, info.Mode().Perm()); err != nil {
				return err
			}
			if err := os.Chtimes(target, info.ModTime(), info.ModTime()); err != nil {
				return err
			}
			// Flush data AND final ownership/mode metadata, bottom-up for directories.
			synced, err := os.Open(target)
			if err != nil {
				return err
			}
			err = synced.Sync()
			synced.Close()
			if err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	err = visit(root, st, ".", 0)
	return entries, total, err
}

func WriteManifest(path string, m Manifest) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > MaxManifestBytes {
		return ErrSpace
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return privatefs.SyncDir(filepath.Dir(path))
}
