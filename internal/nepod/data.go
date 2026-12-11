package nepod

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"

	"golang.org/x/sys/unix"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/store"
)

func fault(code string) error { return &executor.Fault{Code: code} }
func (r *Runtime) dataPath(id, dataID string) string {
	return filepath.Join(r.Root, "nepods", id, "data", dataID)
}
func layout(n *spec.Nepod) string {
	mounts := append([]spec.Mount{}, n.Spec.Container.Mounts...)
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Data < mounts[j].Data })
	b, _ := json.Marshal(mounts)
	return string(b)
}

func (r *Runtime) checkData(ctx context.Context, n *spec.Nepod) (bool, error) {
	saved, err := r.Store.DataLayout(ctx, n.Metadata.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if saved != layout(n) {
		return false, fault("data_layout_changed")
	}
	rows, err := r.Store.DataDirectories(ctx, n.Metadata.ID)
	if err != nil {
		return false, err
	}
	if len(rows) != len(n.Spec.Data) {
		return false, fault("data_state_invalid")
	}
	ready := true
	for _, d := range rows {
		if !d.Ready {
			ready = false
			continue
		}
		for _, path := range []string{filepath.Join(r.Root, "nepods"), filepath.Join(r.Root, "nepods", n.Metadata.ID), filepath.Join(r.Root, "nepods", n.Metadata.ID, "data"), r.dataPath(n.Metadata.ID, d.ID)} {
			if err := privatefs.CheckPath(path, true); err != nil {
				return false, fault("data_missing_or_unsafe")
			}
		}
		var stat unix.Stat_t
		if unix.Lstat(r.dataPath(n.Metadata.ID, d.ID), &stat) != nil || uint64(stat.Dev) != d.Device || uint64(stat.Ino) != d.Inode {
			return false, fault("data_directory_replaced")
		}
	}
	return ready, nil
}
func (r *Runtime) prepareData(ctx context.Context, n *spec.Nepod) error {
	ids := []string{}
	for _, d := range n.Spec.Data {
		ids = append(ids, d.ID)
	}
	if err := r.Store.ReserveLayout(ctx, n.Metadata.ID, layout(n), ids); err != nil {
		return err
	}
	if _, err := r.checkData(ctx, n); err != nil {
		return err
	}
	rows, err := r.Store.DataDirectories(ctx, n.Metadata.ID)
	if err != nil {
		return err
	}
	for _, path := range []string{filepath.Join(r.Root, "nepods"), filepath.Join(r.Root, "nepods", n.Metadata.ID), filepath.Join(r.Root, "nepods", n.Metadata.ID, "data")} {
		// Check each component before descending; never follow a managed symlink.
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := privatefs.CheckPath(path, true); err != nil {
			return err
		}
		if err := privatefs.SyncDir(filepath.Dir(path)); err != nil {
			return err
		}
	}
	for _, d := range rows {
		if d.Ready {
			continue
		}
		path := r.dataPath(n.Metadata.ID, d.ID)
		if n.Spec.InitialBackup != "" {
			if err := backup.ClaimVault(r.Root, n.Metadata.ID, n.Spec.InitialBackup, path); err != nil {
				return fault("initial_backup_unavailable")
			}
		} else {
			if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if err := privatefs.CheckPath(path, true); err != nil {
				return err
			}
			entries, err := os.ReadDir(path)
			if err != nil {
				return err
			}
			if len(entries) != 0 {
				return fault("unclaimed_data_directory")
			}
		}
		var stat unix.Stat_t
		if err := unix.Lstat(path, &stat); err != nil {
			return err
		}
		if err := privatefs.SyncDir(path); err != nil {
			return err
		}
		if err := privatefs.SyncDir(filepath.Dir(path)); err != nil {
			return err
		}
		if err := r.Store.MarkDataReady(ctx, n.Metadata.ID, d.ID, uint64(stat.Dev), uint64(stat.Ino)); err != nil {
			return err
		}
	}
	return nil
}
