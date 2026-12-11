package repository

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
	"uniondeploy/internal/privatefs"
)

const GateFile = ".maintenance.lock"

// A separate open file description per request matters: flock on one shared FD
// would let one request unlock another. The inode is permanent across restarts.
func gate(dir string, build func() (http.Handler, error)) (http.Handler, error) {
	f, err := privatefs.File(filepath.Join(dir, GateFile), true)
	if err != nil {
		return nil, err
	}
	f.Close()
	var mu sync.Mutex
	var current http.Handler
	var epoch string
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := privatefs.File(filepath.Join(dir, GateFile), false)
		if err != nil {
			http.Error(w, "repository unavailable", 503)
			return
		}
		defer f.Close()
		if err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "repository maintenance", 503)
			return
		}
		var marker [129]byte
		n, err := f.ReadAt(marker[:], 0)
		if (err != nil && err != io.EOF) || n > 128 {
			http.Error(w, "repository unavailable", 503)
			return
		}
		// Maintenance touches the gate even after a failed/interrupted destructive
		// command. Refresh upstream's cached quota before accepting further writes.
		token := string(marker[:n])
		err = nil
		mu.Lock()
		if current == nil || epoch != token {
			current, err = build()
			if err == nil {
				epoch = token
			}
		}
		h := current
		mu.Unlock()
		if err != nil || h == nil {
			http.Error(w, "repository unavailable", 503)
			return
		}
		h.ServeHTTP(w, r)
	}), nil
}
func LockMaintenance(dir string) (*os.File, error) {
	if privatefs.CheckPath(dir, true) != nil {
		return nil, privatefs.ErrUnsafePath
	}
	// Refuse receivers from an older agent that do not implement the gate.
	if _, err := os.Lstat(filepath.Join(dir, GateFile)); err != nil {
		return nil, errors.New("repository_receiver_upgrade_required")
	}
	return privatefs.Lock(filepath.Join(dir, GateFile))
}
