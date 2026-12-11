package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
)

const MaxImportBytes = 512 << 20
const maxImportTree = 2 << 30

var ErrImport = errors.New("invalid Vaultwarden data archive")

type directoryIdentity struct {
	Device uint64
	Inode  uint64
}

func identity(dir string) (directoryIdentity, error) {
	var st unix.Stat_t
	if err := privatefs.CheckPath(dir, true); err != nil {
		return directoryIdentity{}, err
	}
	if err := unix.Lstat(dir, &st); err != nil {
		return directoryIdentity{}, err
	}
	return directoryIdentity{uint64(st.Dev), uint64(st.Ino)}, nil
}

// StageVault checks a private copy and publishes only the directory containing the
// database. Entries next to that directory (such as docker-compose.yaml) are discarded.
func StageVault(ctx context.Context, stateDir, id string, input io.Reader) (string, error) {
	if spec.ValidateID(id) != nil {
		return "", ErrImport
	}
	if err := privatefs.CheckPath(stateDir, true); err != nil {
		return "", err
	}
	parent := filepath.Join(stateDir, "vault-imports", id)
	for _, dir := range []string{filepath.Dir(parent), parent} {
		if err := privatefs.Directory(dir); err != nil {
			return "", err
		}
		if err := privatefs.SyncDir(filepath.Dir(dir)); err != nil {
			return "", err
		}
	}
	lock, err := privatefs.Lock(filepath.Join(parent, "upload.lock"))
	if err != nil {
		return "", err
	}
	defer lock.Close()
	work, err := os.MkdirTemp(parent, ".upload-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	tree := filepath.Join(work, "tree")
	if err = os.Mkdir(tree, 0700); err != nil {
		return "", err
	}
	sum := sha256.New()
	compressed := &io.LimitedReader{R: io.TeeReader(input, sum), N: MaxImportBytes + 1}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return "", ErrImport
	}
	defer gz.Close()
	raw := &io.LimitedReader{R: gz, N: maxImportTree + 1}
	tr := tar.NewReader(raw)
	dbDir := ""
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", ErrImport
		}
		name := strings.TrimPrefix(strings.TrimSuffix(h.Name, "/"), "./")
		if name == "." && h.Typeflag == tar.TypeDir {
			continue
		}
		if !filepath.IsLocal(name) || path.Clean(name) != name || strings.Contains(name, "\\") || seen[name] || len(seen) >= MaxEntries {
			return "", ErrImport
		}
		seen[name] = true
		target := filepath.Join(tree, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(target, 0700); err != nil {
				return "", ErrImport
			}
		case tar.TypeReg, tar.TypeRegA:
			if h.Size < 0 || h.Size > raw.N {
				return "", ErrImport
			}
			free, err := Available(work)
			if err != nil || free-ReserveBytes < h.Size {
				return "", ErrSpace
			}
			if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
				return "", ErrImport
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return "", ErrImport
			}
			_, err = io.CopyN(f, tr, h.Size)
			if err == nil {
				err = f.Sync()
			}
			closeErr := f.Close()
			if err != nil || closeErr != nil {
				return "", ErrImport
			}
			if path.Base(name) == "db.sqlite3" {
				if dbDir != "" {
					return "", ErrImport
				}
				dbDir = filepath.Dir(target)
			}
		default:
			return "", ErrImport
		}
	}
	// tar ends at its terminator, gzip verifies the CRC when read through EOF.
	if _, err = io.Copy(io.Discard, raw); err != nil || raw.N == 0 || compressed.N == 0 || dbDir == "" {
		return "", ErrImport
	}
	if err = CheckSQLite(ctx, filepath.Join(dbDir, "db.sqlite3")); err != nil {
		return "", err
	}
	if err = os.Rename(dbDir, filepath.Join(work, "data")); err != nil {
		return "", err
	}
	if err = os.RemoveAll(tree); err != nil {
		return "", err
	}
	data := filepath.Join(work, "data")
	if err = filepath.WalkDir(data, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return privatefs.SyncDir(p)
		}
		return nil
	}); err != nil {
		return "", err
	}
	ident, err := identity(data)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(ident)
	if err != nil {
		return "", err
	}
	marker, err := os.OpenFile(filepath.Join(work, "identity.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, err = marker.Write(b)
	if err == nil {
		err = marker.Sync()
	}
	closeErr := marker.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err = privatefs.SyncDir(work); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(sum.Sum(nil))
	err = privatefs.RenameNew(work, filepath.Join(parent, digest))
	if err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return digest, privatefs.SyncDir(parent)
}

// ClaimVault publishes a complete volume before first start. The saved inode
// distinguishes a retried rename from an unrelated pre-existing volume.
func ClaimVault(stateDir, id, digest, target string) error {
	if spec.ValidateID(id) != nil || !spec.ValidSHA256(digest) {
		return ErrImport
	}
	stage := filepath.Join(stateDir, "vault-imports", id, digest)
	f, err := privatefs.File(filepath.Join(stage, "identity.json"), false)
	if err != nil {
		return err
	}
	defer f.Close()
	var want directoryIdentity
	if err = json.NewDecoder(f).Decode(&want); err != nil {
		return err
	}
	if err = privatefs.RenameNew(filepath.Join(stage, "data"), target); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrExist) {
		return err
	}
	got, err := identity(target)
	if err != nil || got != want {
		return ErrImport
	}
	if err = privatefs.SyncDir(filepath.Dir(target)); err != nil {
		return err
	}
	return privatefs.SyncDir(stage)
}
