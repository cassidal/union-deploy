package nepod

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/docker"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/state"
)

const restoreLabel = "io.uniondeploy.restore"

type vaultProber interface {
	ProbeVault(context.Context, string) (bool, error)
}

func (r *Runtime) restorePlan(op state.Operation, _ json.RawMessage) (executor.Plan, error) {
	return executor.Plan{Version: "vaultwarden-restore-v1", Steps: []executor.Step{{Name: "verify-local-restore", Timeout: 5 * time.Minute,
		Observe: func(ctx context.Context, _ executor.Input) (executor.Observation, error) {
			v, err := r.Store.LocalRestore(ctx, op.ID)
			if err != nil {
				return executor.Unknown, err
			}
			switch v.Phase {
			case "pending":
				return executor.Absent, nil
			case "copying", "checking", "recovering":
				return executor.Recovering, nil
			case "verified":
				return executor.Satisfied, nil
			case "failed":
				return executor.Conflict, &executor.SettledFailure{Code: v.ErrorCode}
			}
			return executor.Conflict, fault("invalid_restore_state")
		}, Apply: func(ctx context.Context, _ executor.Input) error { return r.runRestore(ctx, op) }}}}, nil
}
func (r *Runtime) restorePoint(point string) error {
	if r.restoreHook != nil {
		return r.restoreHook(point)
	}
	return nil
}
func (r *Runtime) restores() string             { return filepath.Join(r.Root, "restores") }
func (r *Runtime) restorePath(id string) string { return filepath.Join(r.restores(), id) }
func (r *Runtime) restoreName(id string) string { return "union-restore-" + r.Owner[:12] + "-" + id }

func (r *Runtime) restoreContainer(ctx context.Context, id string) (*container.InspectResponse, error) {
	c, err := r.Docker.Inspect(ctx, r.restoreName(id))
	if err != nil || c == nil {
		return c, err
	}
	// Deliberately no Nepod label: ordinary reconciliation cannot adopt this
	// container. Only this operation may stop/remove it, even during recovery.
	if c.Config == nil || c.HostConfig == nil || c.State == nil || c.Config.Labels[docker.OwnerLabel] != r.Owner || c.Config.Labels[restoreLabel] != id || c.Config.Labels[docker.NepodLabel] != "" {
		return nil, fault("restore_container_conflict")
	}
	if c.State.Paused || c.State.Dead || c.State.Status == "removing" {
		return nil, fault("restore_container_conflict")
	}
	return c, nil
}
func (r *Runtime) restoreConfig(id, image string) client.ContainerCreateOptions {
	return client.ContainerCreateOptions{Name: r.restoreName(id), Config: &container.Config{
		Image: image, NetworkDisabled: true, Labels: map[string]string{docker.OwnerLabel: r.Owner, restoreLabel: id},
		// Use a dedicated configuration, never production environment/secret refs or
		// admin config.json. NetworkMode=none is the enforcement boundary for egress.
		Env:         []string{"DATA_FOLDER=/data", "CONFIG_FILE=/tmp/union-restore-config.json", "ENV_FILE=/dev/null", "DOMAIN=http://localhost", "ROCKET_ADDRESS=127.0.0.1", "ROCKET_PORT=80", "SIGNUPS_ALLOWED=false", "PUSH_ENABLED=false", "WEB_VAULT_ENABLED=false"},
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}, HostConfig: &container.HostConfig{
		NetworkMode: "none", RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		Mounts:    []mount.Mount{{Type: mount.TypeBind, Source: filepath.Join(r.restorePath(id), "data"), Target: "/data", BindOptions: &mount.BindOptions{CreateMountpoint: false}}},
		LogConfig: container.LogConfig{Type: "none"}, SecurityOpt: []string{"no-new-privileges:true"},
	}}
}
func restoreCode(err error) string {
	var f *executor.Fault
	if errors.As(err, &f) {
		return f.Code
	}
	switch {
	case errors.Is(err, backup.ErrManifest):
		return "restore_manifest_invalid"
	case errors.Is(err, backup.ErrIntegrity):
		return "restore_integrity_failed"
	case errors.Is(err, backup.ErrDatabase):
		return "restore_database_invalid"
	case errors.Is(err, backup.ErrUnsafe):
		return "restore_unsafe_source"
	case errors.Is(err, backup.ErrSpace):
		return "restore_insufficient_space"
	case errors.Is(err, context.Canceled):
		return "restore_interrupted"
	case errors.Is(err, context.DeadlineExceeded):
		return "restore_timeout"
	default:
		return "restore_verification_failed"
	}
}
func (r *Runtime) runRestore(ctx context.Context, op state.Operation) error {
	v, err := r.Store.LocalRestore(ctx, op.ID)
	if err != nil {
		return err
	}
	if v.Phase == "verified" || v.Phase == "failed" {
		return nil
	}
	if v.Phase != "pending" {
		return r.recoverRestore(op, "restore_interrupted")
	}
	// Persist intent before any directory or Docker effect. Reentry only cleans up.
	if err = r.Store.SetRestore(ctx, op.ID, "copying", "", ""); err != nil {
		return err
	}
	work, cancel := context.WithTimeout(ctx, 4*time.Minute)
	err = r.verifyRestore(work, op, v.BackupOperationID)
	cancel()
	if err != nil {
		return r.recoverRestore(op, restoreCode(err))
	}
	return nil
}
func (r *Runtime) verifyRestore(ctx context.Context, op state.Operation, source string) error {
	if err := r.restorePoint("prepared"); err != nil {
		return err
	}
	var base string
	var m backup.Manifest
	v, err := r.Store.LocalRestore(ctx, op.ID)
	if err != nil {
		return err
	}
	if v.DestinationID != "" {
		if err = r.clearRestoreDownload(op.ID); err != nil {
			return err
		}
		session, err := r.openDestination(ctx, v.DestinationID, v.DestinationGeneration)
		if err != nil {
			return err
		}
		base = r.restoreDownload(op.ID)
		err = session.Fetch(ctx, v.SnapshotID, base)
		session.Close()
		if err != nil {
			return err
		}
		m, err = backup.ReadManifest(filepath.Join(base, "manifest.json"))
		if err != nil {
			return err
		}
	} else {
		base, m, err = r.savedManifest(ctx, source)
		if err != nil {
			return err
		}
	}
	if m.NepodID != op.Resource.ID {
		return backup.ErrManifest
	}
	d, err := decode(state.Operation{Generation: m.Generation}, m.Document)
	if err != nil || !backupScope(d.n) {
		return fault("unsupported_backup_layout")
	}
	if err = privatefs.Directory(r.restores()); err != nil {
		return err
	}
	free, err := backup.Available(r.restores())
	if err != nil {
		return err
	}
	if free <= backup.ReserveBytes {
		return backup.ErrSpace
	}
	dest := r.restorePath(op.ID)
	if err = os.Mkdir(dest, 0700); err != nil {
		return err
	}
	if err = backup.CopyVerified(ctx, filepath.Join(base, "data"), filepath.Join(dest, "data"), m, free-backup.ReserveBytes); err != nil {
		return err
	}
	if err = backup.WriteManifest(filepath.Join(dest, "manifest.json"), m); err != nil {
		return err
	}
	if m.Version == backup.VolumeManifest {
		if err = r.Store.SetRestore(ctx, op.ID, "checking", "", ""); err != nil {
			return err
		}
		if err = backup.VerifyRecovery(ctx, base, m); err != nil {
			return err
		}
		if err = privatefs.SyncDir(r.restores()); err != nil {
			return err
		}
		if err = r.clearRestoreDownload(op.ID); err != nil {
			return err
		}
		return r.Store.SetRestore(ctx, op.ID, "verified", "", "")
	}
	if _, ok := r.Docker.(vaultProber); !ok {
		return fault("restore_probe_unavailable")
	}
	if err = backup.CheckSQLite(ctx, filepath.Join(dest, "data", "db.sqlite3")); err != nil {
		return err
	}
	if err = privatefs.SyncDir(dest); err != nil {
		return err
	}
	if err = privatefs.SyncDir(r.restores()); err != nil {
		return err
	}
	imageRef := m.Image
	if m.Version == "union-backup/v2" {
		if err = backup.VerifyRecovery(ctx, base, m); err != nil {
			return err
		}
		archiver, ok := r.Docker.(docker.ImageArchive)
		if !ok {
			return fault("image_archive_unavailable")
		}
		file, err := privatefs.File(filepath.Join(base, "recovery", "image.tar"), false)
		if err != nil {
			return err
		}
		err = archiver.LoadImage(ctx, file)
		file.Close()
		if err != nil {
			return err
		}
		imageRef = m.ImageID
		loaded, err := r.Docker.Image(ctx, imageRef)
		if err != nil {
			return err
		}
		if loaded != imageRef {
			return backup.ErrIntegrity
		}
	}
	if err = r.clearRestoreDownload(op.ID); err != nil {
		return err
	}
	if err = r.restorePoint("copied"); err != nil {
		return err
	}
	image, err := r.Docker.Image(ctx, imageRef)
	if err != nil {
		return err
	}
	if image == "" {
		if err = r.Docker.Pull(ctx, m.Image); err != nil {
			return err
		}
	}
	if c, err := r.restoreContainer(ctx, op.ID); err != nil {
		return err
	} else if c != nil {
		return fault("restore_container_conflict")
	}
	if err = r.Docker.Create(ctx, r.restoreConfig(op.ID, imageRef)); err != nil {
		return err
	}
	c, err := r.restoreContainer(ctx, op.ID)
	if err != nil {
		return err
	}
	if c == nil {
		return fault("restore_container_missing")
	}
	if err = r.Store.SetRestore(ctx, op.ID, "checking", c.ID, ""); err != nil {
		return err
	}
	if err = r.restorePoint("created"); err != nil {
		return err
	}
	// Validate the isolation actually returned by Docker before starting it.
	if !c.HostConfig.NetworkMode.IsNone() || len(c.HostConfig.PortBindings) != 0 || c.HostConfig.Privileged || !c.HostConfig.RestartPolicy.IsNone() || len(c.Mounts) != 1 || c.Mounts[0].Source != filepath.Join(dest, "data") || c.Mounts[0].Destination != "/data" {
		return fault("restore_isolation_failed")
	}
	if err = r.Docker.Start(ctx, c.ID); err != nil {
		return err
	}
	if err = r.restorePoint("started"); err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		ok, e := r.Docker.(vaultProber).ProbeVault(probeCtx, c.ID)
		if ok && e == nil {
			break
		}
		select {
		case <-probeCtx.Done():
			return fault("restore_health_failed")
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err = r.Docker.Stop(ctx, c.ID); err != nil {
		return err
	}
	c, err = r.restoreContainer(ctx, op.ID)
	if err != nil {
		return err
	}
	if c == nil || c.State.Running || c.State.Restarting || c.State.ExitCode != 0 || c.State.OOMKilled {
		return fault("restore_unclean_stop")
	}
	if err = r.restorePoint("stopped"); err != nil {
		return err
	}
	// Boot may run migrations. Check the candidate again after a clean shutdown.
	if err = backup.CheckSQLite(ctx, filepath.Join(dest, "data", "db.sqlite3")); err != nil {
		return err
	}
	if err = r.restorePoint("verified"); err != nil {
		return err
	}
	return r.Store.SetRestore(ctx, op.ID, "verified", c.ID, "")
}
func (r *Runtime) recoverRestore(op state.Operation, code string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	v, err := r.Store.LocalRestore(ctx, op.ID)
	if err != nil {
		return err
	}
	if v.Phase == "verified" || v.Phase == "failed" {
		return nil
	}
	if v.ErrorCode != "" {
		code = v.ErrorCode
	}
	// A failed journal write (e.g. ENOSPC) must not prevent stopping the candidate.
	phaseErr := r.Store.SetRestore(ctx, op.ID, "recovering", v.ContainerID, code)
	c, err := r.restoreContainer(ctx, op.ID)
	if err != nil {
		return err
	}
	if c != nil {
		if err = r.Docker.RestartPolicy(ctx, c.ID, container.RestartPolicy{Name: container.RestartPolicyDisabled}); err != nil {
			return err
		}
		// Finish a previous in-flight start/stop before removing the container.
		if err = r.Docker.Stop(ctx, c.ID); err != nil {
			return err
		}
		if err = r.Docker.Remove(ctx, c.ID); err != nil {
			return err
		}
	}
	// Never delete data until Docker confirms the owned candidate is absent.
	if c, err = r.restoreContainer(ctx, op.ID); err != nil {
		return err
	} else if c != nil {
		return fault("restore_cleanup_pending")
	}
	if _, err = os.Lstat(r.restores()); !os.IsNotExist(err) {
		if err = privatefs.CheckPath(r.restores(), true); err != nil {
			return err
		}
		root, e := os.OpenRoot(r.restores())
		if e != nil {
			return e
		}
		err = root.RemoveAll(op.ID)
		root.Close()
		if err != nil {
			return err
		}
		if err = privatefs.SyncDir(r.restores()); err != nil {
			return err
		}
	}
	if err = r.clearRestoreDownload(op.ID); err != nil {
		return err
	}
	if phaseErr != nil {
		if err = r.Store.SetRestore(ctx, op.ID, "recovering", v.ContainerID, code); err != nil {
			return err
		}
	}
	return r.Store.SetRestore(ctx, op.ID, "failed", "", code)
}

func (r *Runtime) restoreDownload(id string) string { return filepath.Join(r.Root, "downloads", id) }
func (r *Runtime) clearRestoreDownload(id string) error {
	base := filepath.Join(r.Root, "downloads")
	if err := privatefs.Directory(base); err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.RemoveAll(id); err != nil {
		return err
	}
	return privatefs.SyncDir(base)
}
