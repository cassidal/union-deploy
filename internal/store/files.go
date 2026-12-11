package store

import (
	"errors"
	"os"
	"path/filepath"
	"uniondeploy/internal/privatefs"
)

var (
	ErrLocked          = privatefs.ErrLocked
	ErrUnsafePath      = privatefs.ErrUnsafePath
	ErrMissingDatabase = errors.New("initialized state database is missing or empty; restore it instead of reinitializing")
)

func PrivateDirectory(dir string) error                      { return privatefs.Directory(dir) }
func checkPath(path string, directory bool) error            { return privatefs.CheckPath(path, directory) }
func privateFile(path string, create bool) (*os.File, error) { return privatefs.File(path, create) }
func syncDir(dir string) error                               { return privatefs.SyncDir(dir) }
func lockDirectory(dir string) (*os.File, error) {
	if err := PrivateDirectory(dir); err != nil {
		return nil, err
	}
	return privatefs.Lock(filepath.Join(dir, "agent.lock"))
}
