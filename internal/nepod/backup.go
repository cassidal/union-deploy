package nepod

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"uniondeploy/internal/docker"

	"github.com/moby/moby/api/types/container"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

const backupCopyLimit = 2 * time.Minute
const backupRecoveryLimit = 15 * time.Second

func (r *Runtime) backupPlan(op state.Operation, doc json.RawMessage) (executor.Plan, error) {
	d, err := decode(op, doc)
	if err != nil {
		return executor.Plan{}, err
	}
	return executor.Plan{Version: "vaultwarden-backup-v1", Steps: []executor.Step{{Name: "stop-and-copy", Timeout: 3 * time.Minute,
		Observe: func(ctx context.Context, _ executor.Input) (executor.Observation, error) {
			b, err := r.Store.LocalBackup(ctx, op.ID)
			if err != nil {
				return executor.Unknown, err
			}
			switch b.Phase {
			case "pending":
				return executor.Absent, nil
			case "copying", "recovering":
				return executor.Recovering, nil
			case "failed":
				return executor.Conflict, &executor.SettledFailure{Code: b.ErrorCode}
			case "ready":
				return executor.Satisfied, nil
			}
			return executor.Conflict, fault("invalid_backup_state")
		},
		Apply: func(ctx context.Context, _ executor.Input) error { return r.runBackup(ctx, op, d, doc) },
	}}}, nil
}
func (r *Runtime) backupPoint(phase string) error {
	if r.backupHook != nil {
		return r.backupHook(phase)
	}
	return nil
}
func (r *Runtime) staging() string                     { return filepath.Join(r.Root, "staging") }
func (r *Runtime) backupPath(id, suffix string) string { return filepath.Join(r.staging(), id+suffix) }
func (r *Runtime) cleanBackup(id string) error {
	if err := privatefs.CheckPath(r.staging(), true); err != nil {
		return err
	}
	root, err := os.OpenRoot(r.staging())
	if err != nil {
		return err
	}
	defer root.Close()
	for _, suffix := range []string{".partial", ".ready"} {
		if err = root.RemoveAll(id + suffix); err != nil {
			return err
		}
	}
	return privatefs.SyncDir(r.staging())
}

// Generic backups cover declared mounts. The Vaultwarden preset additionally
// requires the default SQLite layout to avoid certifying an incomplete vault.
func backupScope(n *spec.Nepod) bool {
	if n.Spec.UsesVolumeBackup() {
		return true
	}

	if !n.Spec.IsVaultwarden() || len(n.Spec.Data) != 1 || len(n.Spec.Container.Mounts) != 1 || n.Spec.Container.Mounts[0].Target != "/data" {
		return false
	}
	for _, key := range []string{"DATA_FOLDER", "DATABASE_URL", "ATTACHMENTS_FOLDER", "SENDS_FOLDER", "RSA_KEY_FILENAME", "CONFIG_FILE", "ICON_CACHE_FOLDER"} {
		if _, ok := n.Spec.Container.Environment[key]; ok {
			return false
		}
		if _, ok := n.Spec.Container.Secrets[key]; ok {
			return false
		}
	}
	return true
}
func (r *Runtime) backupPreflight(ctx context.Context, d desired) (*container.InspectResponse, string, error) {
	if !backupScope(d.n) {
		return nil, "", fault("unsupported_backup_layout")
	}
	ready, err := r.checkData(ctx, d.n)
	if err != nil {
		return nil, "", err
	}
	if !ready {
		return nil, "", fault("data_not_ready")
	}
	source := r.dataPath(d.n.Metadata.ID, d.n.Spec.Data[0].ID)
	if d.n.Spec.UsesVolumeBackup() {
		source = filepath.Dir(source)
	} else if err := checkVaultSource(source); err != nil {
		return nil, "", err
	}
	if err = privatefs.CheckPath(r.staging(), true); err != nil {
		return nil, "", err
	}
	free, err := backup.Available(r.staging())
	if err != nil {
		return nil, "", err
	}
	if free <= backup.ReserveBytes {
		return nil, "", backup.ErrSpace
	}
	entries, size, err := backup.Walk(ctx, source, "", r.stagingLimits().MaxBytes-backup.MaxManifestBytes)
	if err != nil {
		return nil, "", err
	}
	if d.n.Spec.UsesVolumeBackup() && !backup.MatchesVolumes(entries, d.n.Spec.Data) {
		return nil, "", fault("data_layout_changed")
	}
	if _, err = r.ensureStaging(ctx, size); err != nil {
		return nil, "", err
	}
	c, err := r.owned(ctx, d)
	if err != nil {
		return nil, "", err
	}
	current, err := r.current(ctx, d, c)
	if err != nil {
		return nil, "", err
	}
	if !current || c.State.Restarting {
		return nil, "", fault("container_config_conflict")
	}
	return c, source, nil
}
func checkVaultSource(source string) error {
	// A missing DB must not be certified as a valid empty vault.
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat("db.sqlite3")
	if err != nil || !info.Mode().IsRegular() || info.Size() < 16 {
		return fault("vault_database_missing")
	}
	if info, err := root.Lstat("config.json"); err == nil {
		if !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return fault("unsupported_backup_layout")
		}
		f, err := root.Open("config.json")
		if err != nil {
			return err
		}
		var config map[string]any
		err = json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&config)
		f.Close()
		if err != nil {
			return fault("unsupported_backup_layout")
		}
		for _, key := range []string{"data_folder", "database_url", "attachments_folder", "sends_folder", "rsa_key_filename", "config_file", "icon_cache_folder"} {
			if value, ok := config[key]; ok && value != nil && value != "" {
				return fault("unsupported_backup_layout")
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}
func backupCode(err error) string {
	var f *executor.Fault
	if errors.As(err, &f) {
		return f.Code
	}
	if errors.Is(err, backup.ErrSpace) || errors.Is(err, syscall.ENOSPC) {
		return "backup_insufficient_space"
	}
	if errors.Is(err, backup.ErrUnsafe) {
		return "backup_unsafe_source"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "backup_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "backup_interrupted"
	}
	return "backup_copy_failed"
}
func (r *Runtime) runBackup(ctx context.Context, op state.Operation, d desired, doc json.RawMessage) error {
	r.stagingMu.Lock()
	defer r.stagingMu.Unlock()
	b, err := r.Store.LocalBackup(ctx, op.ID)
	if err != nil {
		return err
	}
	if b.Phase == "ready" || b.Phase == "failed" {
		return nil
	}
	if b.Phase != "pending" {
		return r.recoverBackup(op, d, "backup_interrupted")
	}
	preflight, cancel := context.WithTimeout(ctx, 30*time.Second)
	c, source, err := r.backupPreflight(preflight, d)
	cancel()
	if err != nil {
		save, stop := context.WithTimeout(context.Background(), backupRecoveryLimit)
		defer stop()
		return r.Store.SetBackup(save, op.ID, "failed", "", backupCode(err), nil)
	}
	// This commit precedes disabling restart or stopping Docker. Any restart
	// after this point discards the attempt, even if copying had not yet begun.
	if err = r.Store.BeginBackupAssets(ctx, op.ID, c.ID); err != nil {
		return err
	}
	if err = r.backupPoint("prepared"); err != nil {
		return r.recoverBackup(op, d, backupCode(err))
	}
	assetsCtx, stopAssets := context.WithTimeout(ctx, 45*time.Second)
	assets, err := r.backupAssets(assetsCtx, op.ID, d.n, c)
	stopAssets()
	if err != nil {
		return r.recoverBackup(op, d, backupCode(err))
	}
	// Re-estimate after archiving, before any stop intent or Docker effect.
	usage, err := r.stagingUsage(ctx)
	if err == nil {
		budget := min(usage.FreeBytes-backup.ReserveBytes-backup.MaxManifestBytes, r.stagingLimits().MaxBytes-usage.Bytes-backup.MaxManifestBytes)
		_, _, err = backup.Walk(ctx, source, "", budget)
	}
	if err != nil {
		return r.recoverBackup(op, d, backupCode(err))
	}
	if err = r.Store.RequestBackupStop(ctx, op.ID); err != nil {
		return r.recoverBackup(op, d, backupCode(err))
	}
	copyCtx, cancel := context.WithTimeout(ctx, backupCopyLimit)
	captured, err := r.copyStopped(copyCtx, op, d, doc, c.ID, source, assets, c.Image)
	cancel()
	if err != nil {
		return r.recoverBackup(op, d, backupCode(err))
	}
	// Resume before publication. If either resume or publication is interrupted,
	// persisted phase remains copying: startup discards the unpublished snapshot.
	recovery, stop := context.WithTimeout(context.Background(), backupRecoveryLimit)
	err = r.resumeBackup(recovery, d, c.ID)
	stop()
	if err != nil {
		return r.recoverBackup(op, d, "backup_resume_failed")
	}
	if err = r.backupPoint("resumed"); err != nil {
		return r.recoverBackup(op, d, backupCode(err))
	}
	if ctx.Err() != nil {
		return r.recoverBackup(op, d, "backup_interrupted")
	}
	if err = os.Rename(r.backupPath(op.ID, ".partial"), r.backupPath(op.ID, ".ready")); err == nil {
		err = privatefs.SyncDir(r.staging())
	}
	if err == nil {
		err = r.backupPoint("published")
	}
	if err != nil {
		return r.recoverBackup(op, d, backupCode(err))
	}
	return r.Store.SetBackup(ctx, op.ID, "ready", c.ID, "", &captured)
}
func (r *Runtime) copyStopped(ctx context.Context, op state.Operation, d desired, doc json.RawMessage, id, source string, assets []backup.Entry, imageID string) (time.Time, error) {
	if err := r.Docker.RestartPolicy(ctx, id, container.RestartPolicy{Name: container.RestartPolicyDisabled}); err != nil {
		return time.Time{}, err
	}
	c, err := r.owned(ctx, d)
	if err != nil {
		return time.Time{}, err
	}
	if c == nil || c.ID != id || !c.HostConfig.RestartPolicy.IsNone() {
		return time.Time{}, fault("backup_container_changed")
	}
	if c.State.Running || c.State.Restarting {
		if err = r.Docker.Stop(ctx, id); err != nil {
			return time.Time{}, err
		}
	}
	c, err = r.owned(ctx, d)
	if err != nil {
		return time.Time{}, err
	}
	if c == nil || c.ID != id || c.State.Running || c.State.Restarting {
		return time.Time{}, fault("backup_container_not_stopped")
	}
	if err = r.Store.ConfirmBackupStopped(ctx, op.ID); err != nil {
		return time.Time{}, err
	}
	if c.State.ExitCode != 0 || c.State.OOMKilled {
		return time.Time{}, fault("backup_unclean_stop")
	}
	captured := time.Now().UTC()
	if err = r.backupPoint("stopped"); err != nil {
		return time.Time{}, err
	}
	if ready, err := r.checkData(ctx, d.n); err != nil {
		return time.Time{}, err
	} else if !ready {
		return time.Time{}, fault("data_not_ready")
	}
	free, err := backup.Available(r.staging())
	if err != nil {
		return time.Time{}, err
	}
	if free <= backup.ReserveBytes {
		return time.Time{}, backup.ErrSpace
	}
	work := r.backupPath(op.ID, ".partial")

	usage, err := r.stagingUsage(ctx)
	if err != nil {
		return time.Time{}, err
	}
	budget := min(free-backup.ReserveBytes-backup.MaxManifestBytes, r.stagingLimits().MaxBytes-usage.Bytes-backup.MaxManifestBytes)
	entries, _, err := backup.Walk(ctx, source, filepath.Join(work, "data"), budget)
	if err != nil {
		return time.Time{}, err
	}
	if d.n.Spec.UsesVolumeBackup() {
		if !backup.MatchesVolumes(entries, d.n.Spec.Data) {
			return time.Time{}, fault("data_layout_changed")
		}
	} else if err := checkVaultHeader(work); err != nil {
		return time.Time{}, err
	}
	again, err := r.owned(ctx, d)
	if err != nil {
		return time.Time{}, err
	}
	if again == nil || again.ID != id || again.State.Running || again.State.Restarting || !again.HostConfig.RestartPolicy.IsNone() || again.State.StartedAt != c.State.StartedAt || again.State.FinishedAt != c.State.FinishedAt {
		return time.Time{}, fault("backup_container_changed")
	}
	manifest := backup.Manifest{Version: "union-backup/v2", ImageID: imageID, RecoveryEntries: assets, Method: "stop-and-copy", OperationID: op.ID, NepodID: d.n.Metadata.ID, Generation: d.generation, Image: d.n.Spec.Container.Image, DataID: d.n.Spec.Data[0].ID, CapturedAt: captured, Document: doc, Entries: entries}
	if d.n.Spec.UsesVolumeBackup() {
		manifest.Version = backup.VolumeManifest
		manifest.DataID = ""
	}
	if err = backup.WriteManifest(filepath.Join(work, "manifest.json"), manifest); err != nil {
		return time.Time{}, err
	}
	if err = privatefs.SyncDir(r.staging()); err != nil {
		return time.Time{}, err
	}
	if err = r.backupPoint("copied"); err != nil {
		return time.Time{}, err
	}
	return captured, ctx.Err()
}
func checkVaultHeader(work string) error {
	// Recheck the stopped copy, not only the preflight view of live data.
	db, err := os.Open(filepath.Join(work, "data", "db.sqlite3"))
	if err != nil {
		return fault("vault_database_missing")
	}
	header := make([]byte, 16)
	_, err = io.ReadFull(db, header)
	db.Close()
	if err != nil || string(header) != "SQLite format 3\x00" {
		return fault("vault_database_invalid")
	}
	return nil
}
func (r *Runtime) resumeBackup(ctx context.Context, d desired, id string) error {
	// Preserve the original container/data, but honor the latest running/suspended
	// intent. A newer image generation is handled by its queued apply afterwards.
	resource, err := r.Store.Resource(ctx, state.ResourceRef{Kind: spec.KindNepod, ID: d.n.Metadata.ID})
	if err != nil {
		return err
	}
	latest, err := decode(state.Operation{Generation: resource.Generation}, resource.Document)
	if err != nil {
		return err
	}
	ready, err := r.checkData(ctx, d.n)
	if err != nil {
		return err
	}
	if !ready {
		return fault("data_not_ready")
	}
	c, err := r.owned(ctx, d)
	if err != nil {
		return err
	}
	if c == nil || c.ID != id {
		return fault("backup_container_changed")
	}
	if latest.n.Spec.State == spec.StateRunning {
		if !c.State.Running && !c.State.Restarting {
			if err = r.Docker.Start(ctx, id); err != nil {
				return err
			}
		}
	} else {
		if err = r.Docker.RestartPolicy(ctx, id, container.RestartPolicy{Name: container.RestartPolicyDisabled}); err != nil {
			return err
		}
		if c.State.Running || c.State.Restarting {
			if err = r.Docker.Stop(ctx, id); err != nil {
				return err
			}
		}
	}
	if err = r.Docker.RestartPolicy(ctx, id, policy(latest)); err != nil {
		return err
	}
	c, err = r.owned(ctx, d)
	if err != nil {
		return err
	}
	if c == nil || c.ID != id || c.State.Restarting || c.State.Running != (latest.n.Spec.State == spec.StateRunning) {
		return fault("backup_resume_failed")
	}
	p := policy(latest)
	if !c.HostConfig.RestartPolicy.IsSame(&p) {
		return fault("backup_resume_failed")
	}
	return nil
}
func (r *Runtime) recoverBackup(op state.Operation, d desired, code string) error {
	ctx, cancel := context.WithTimeout(context.Background(), backupRecoveryLimit)
	defer cancel()
	b, err := r.Store.LocalBackup(ctx, op.ID)
	if err != nil {
		return err
	}
	if b.ErrorCode != "" {
		code = b.ErrorCode
	}
	// The already committed copying phase is sufficient for crash recovery.
	// A full disk must not make an extra journal write a prerequisite to resume.
	phaseErr := r.Store.SetBackup(ctx, op.ID, "recovering", b.ContainerID, code, nil)
	// Remove incomplete data before permitting the application to write again.
	// Cleanup errors never suppress the independent attempt to restart the app.
	cleanupErr := r.cleanBackup(op.ID)
	var resumeErr error
	if b.StopRequested && !b.StopConfirmed {
		c, e := r.owned(ctx, d)
		resumeErr = e
		if e == nil {
			if c == nil || c.ID != b.ContainerID {
				resumeErr = fault("backup_container_changed")
			} else {
				// Finish any previous stop before deciding whether to start. Never infer
				// successful compensation merely from Running while Stop is in flight.
				if c.State.Running || c.State.Restarting {
					resumeErr = r.Docker.Stop(ctx, b.ContainerID)
				}
				if resumeErr == nil {
					c, resumeErr = r.owned(ctx, d)
					if resumeErr == nil && (c == nil || c.ID != b.ContainerID || c.State.Running || c.State.Restarting) {
						resumeErr = fault("backup_container_not_stopped")
					}
				}
				if resumeErr == nil {
					// The stop was proved in this process; a failed persistence write
					// must not prevent restoring availability. Recovery may prove it again.
					_ = r.Store.ConfirmBackupStopped(ctx, op.ID)
				}
			}
		}
	}
	if b.StopRequested && resumeErr == nil {
		resumeErr = r.resumeBackup(ctx, d, b.ContainerID)
	}
	if cleanupErr != nil || resumeErr != nil {
		return errors.New("backup recovery pending")
	}
	if phaseErr != nil {
		if err = r.Store.SetBackup(ctx, op.ID, "recovering", b.ContainerID, code, nil); err != nil {
			return err
		}
	}
	return r.Store.SetBackup(ctx, op.ID, "failed", b.ContainerID, code, nil)
}

// Save the exact running image and environment before stopping the vault. These
// files are private staging and become encrypted together with /data in restic.
func (r *Runtime) backupAssets(ctx context.Context, id string, n *spec.Nepod, c *container.InspectResponse) ([]backup.Entry, error) {
	archiver, ok := r.Docker.(docker.ImageArchive)
	if !ok {
		return nil, fault("image_archive_unavailable")
	}
	imageID, err := r.Docker.Image(ctx, n.Spec.Container.Image)
	if err != nil {
		return nil, err
	}
	if c.Image != imageID || len(imageID) != 71 || !strings.HasPrefix(imageID, "sha256:") || !spec.ValidSHA256(imageID[7:]) {
		return nil, fault("backup_image_changed")
	}
	values := map[string]string{}
	for key, ref := range n.Spec.Container.Secrets {
		found := false
		for _, env := range c.Config.Env {
			name, value, _ := strings.Cut(env, "=")
			if name == key {
				values[ref] = value
				found = true
				break
			}
		}
		if !found {
			return nil, fault("backup_secret_unavailable")
		}
	}
	raw, err := json.Marshal(values)
	if err != nil || int64(len(raw)) > backup.MaxSecretBundleBytes {
		return nil, backup.ErrSpace
	}
	usage, err := r.stagingUsage(ctx)
	if err != nil {
		return nil, err
	}
	budget := min(backup.MaxImageBytes, r.stagingLimits().MaxBytes-usage.Bytes-backup.MaxManifestBytes-int64(len(raw)), usage.FreeBytes-backup.ReserveBytes-backup.MaxManifestBytes-int64(len(raw)))
	if budget <= 0 {
		return nil, backup.ErrSpace
	}
	work := r.backupPath(id, ".partial")
	if err = os.Mkdir(work, 0700); err != nil {
		return nil, err
	}
	dir := filepath.Join(work, "recovery")
	if err = os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, "secrets.json"), raw, 0600); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "image.tar"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stream, err := archiver.SaveImage(ctx, imageID)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	size, err := io.Copy(f, io.LimitReader(stream, budget))
	if err != nil {
		return nil, err
	}
	// Detect overflow without writing beyond the staging limit.
	var extra [1]byte
	count, e := stream.Read(extra[:])
	if count != 0 || e != io.EOF || size == 0 {
		return nil, backup.ErrSpace
	}
	if err = f.Sync(); err != nil {
		return nil, err
	}
	secret, err := os.Open(filepath.Join(dir, "secrets.json"))
	if err != nil {
		return nil, err
	}
	err = secret.Sync()
	secret.Close()
	if err != nil {
		return nil, err
	}
	if err = privatefs.SyncDir(dir); err != nil {
		return nil, err
	}
	return backup.HashTree(ctx, dir, budget+int64(len(raw)))
}
