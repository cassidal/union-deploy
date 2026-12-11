package nepod

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/store"
)

type StagingLimits struct {
	MaxBytes  int64
	MaxCopies int
}

func DefaultStagingLimits() StagingLimits { return StagingLimits{10 << 30, 16} }
func (l StagingLimits) Validate() error {
	if l.MaxBytes < 128<<20 || l.MaxBytes > 1<<50 || l.MaxCopies < 1 || l.MaxCopies > 1024 {
		return errors.New("invalid staging limits")
	}
	return nil
}
func (r *Runtime) stagingLimits() StagingLimits {
	if r.Limits.MaxBytes == 0 {
		return DefaultStagingLimits()
	}
	return r.Limits
}
func (r *Runtime) stagingUsage(ctx context.Context) (store.StagingStatus, error) {
	limits := r.stagingLimits()
	v := store.StagingStatus{MaxBytes: limits.MaxBytes, MaxCopies: limits.MaxCopies, ObservedAt: time.Now().UTC()}
	if err := privatefs.CheckPath(r.staging(), true); err != nil {
		return v, err
	}
	entries, err := os.ReadDir(r.staging())
	if err != nil {
		return v, err
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return v, ctx.Err()
		}
		name := entry.Name()
		id := strings.TrimSuffix(strings.TrimSuffix(name, ".ready"), ".partial")
		if id == name || spec.ValidateID(id) != nil || !entry.IsDir() {
			return v, backup.ErrUnsafe
		}
		// Unknown directories are accounted for, never silently removed.
		_, size, err := backup.Walk(ctx, filepath.Join(r.staging(), name), "", 1<<62)
		if err != nil {
			return v, err
		}
		if size > (1<<62)-v.Bytes {
			return v, backup.ErrSpace
		}
		v.Bytes += size
		v.Copies++
	}
	v.FreeBytes, err = backup.Available(r.staging())
	return v, err
}
func (r *Runtime) finishStagingDeletion(ctx context.Context, id string) error {
	if err := r.cleanBackup(id); err != nil {
		return err
	}
	return r.Store.FinishStagingGC(ctx, id)
}

// Caller holds stagingMu. Running readers are pinned transactionally by their
// queued/running operations, not by this mutex.
func (r *Runtime) ensureStaging(ctx context.Context, needed int64) (int64, error) {
	for {
		pending, err := r.Store.PendingStagingGC(ctx)
		if err != nil {
			return 0, err
		}
		if pending != "" {
			if err = r.finishStagingDeletion(ctx, pending); err != nil {
				return 0, err
			}
			continue
		}
		v, err := r.stagingUsage(ctx)
		if err != nil {
			v.ErrorCode = "staging_unsafe"
			_ = r.Store.ObserveStaging(ctx, v)
			return 0, err
		}
		quota := v.MaxBytes - v.Bytes - backup.MaxManifestBytes
		space := v.FreeBytes - backup.ReserveBytes - backup.MaxManifestBytes
		code := ""
		if v.Copies >= v.MaxCopies || quota < needed {
			code = "staging_limit"
		} else if space < needed {
			code = "staging_insufficient_space"
		}
		if code == "" {
			if err = r.Store.ObserveStaging(ctx, v); err != nil {
				return 0, err
			}
			return min(quota, space), nil
		}
		id, err := r.Store.ClaimStagingGC(ctx)
		if err != nil {
			return 0, err
		}
		if id != "" {
			if err = r.finishStagingDeletion(ctx, id); err != nil {
				return 0, err
			}
			continue
		}
		v.ErrorCode = code
		if err = r.Store.ObserveStaging(ctx, v); err != nil {
			return 0, err
		}
		return 0, fault(code)
	}
}
func (r *Runtime) MaintainStaging(ctx context.Context) error {
	if !r.stagingMu.TryLock() {
		return nil
	}
	defer r.stagingMu.Unlock()
	_, err := r.ensureStaging(ctx, 1)
	// Backpressure is visible in status, not fatal to the autonomous loop.
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// A ticker uses monotonic elapsed time; persisted deadlines use UTC. It exists
// only with the runtime, and is owned/shut down before closing SQLite.
func (r *Runtime) StartAutomation(parent context.Context, interval time.Duration) *Reconciler {
	ctx, cancel := context.WithCancel(parent)
	loop := &Reconciler{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(loop.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			step, stop := context.WithTimeout(ctx, 30*time.Second)
			_ = r.MaintainStaging(step)
			err := r.Store.AutomationTick(step, time.Now().UTC())
			stop()
			if err != nil && ctx.Err() != nil {
				return
			}
			// A full disk may temporarily prevent a journal update; leave the previous
			// transaction intact and try the same slots later, never spin or lose them.
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return loop
}
