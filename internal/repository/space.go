package repository

import (
	"context"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"time"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/state"
)

// Space is a live filesystem observation, not a promise of future capacity.
type Space = state.RepositoryStorage

func ObserveSpace(ctx context.Context, data, id string, quota int64) *Space {
	v := &Space{QuotaBytes: quota, Maintenance: "operator_required", ObservedAt: time.Now().UTC()}
	if privatefs.CheckPath(data, true) != nil {
		v.ErrorCode = "repository_space_unavailable"
		return v
	}
	free, err := backup.Available(data)
	if err != nil {
		v.ErrorCode = "repository_space_unavailable"
		return v
	}
	v.FreeBytes = free
	root := filepath.Join(data, id)
	if _, err = os.Lstat(root); os.IsNotExist(err) {
		v.QuotaRemainingBytes = quota
		return v
	}
	_, size, err := backup.Walk(ctx, root, "", 1<<62)
	if err != nil {
		v.ErrorCode = "repository_space_unavailable"
		return v
	}
	v.UsedBytes = size
	v.QuotaRemainingBytes = max(0, quota-size)
	f, err := privatefs.File(filepath.Join(data, GateFile), false)
	if err != nil {
		v.Maintenance = "receiver_upgrade_required"
	} else {
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			v.Maintenance = "running"
		} else if err != nil {
			v.ErrorCode = "repository_maintenance_unavailable"
		}
	}
	return v
}
