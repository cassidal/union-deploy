package nepod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func remoteCode(err error) string {
	var f *executor.Fault
	if errors.As(err, &f) {
		return f.Code
	}
	switch {
	case errors.Is(err, remote.ErrVersion):
		return "restic_version_unavailable"
	case errors.Is(err, secrets.ErrUnavailable):
		return "secret_unavailable"
	case errors.Is(err, backup.ErrManifest), errors.Is(err, backup.ErrIntegrity), errors.Is(err, backup.ErrUnsafe):
		return "remote_backup_invalid"
	case errors.Is(err, backup.ErrSpace):
		return "remote_insufficient_space"
	case errors.Is(err, context.Canceled):
		return "remote_interrupted"
	case errors.Is(err, context.DeadlineExceeded):
		return "remote_timeout"
	default:
		return "remote_repository_unavailable"
	}
}
func decodeDestination(raw json.RawMessage) (*spec.BackupDestination, error) {
	v, err := spec.DecodeJSON(raw)
	if err != nil {
		return nil, err
	}
	d, ok := v.(*spec.BackupDestination)
	if !ok {
		return nil, errors.New("not a destination")
	}
	return d, nil
}
func (r *Runtime) destinationPlan(op state.Operation, doc json.RawMessage) (executor.Plan, error) {
	d, err := decodeDestination(doc)
	if err != nil {
		return executor.Plan{}, err
	}
	return executor.Plan{Version: "restic-destination-v1", Steps: []executor.Step{{Name: "connect-repository", Timeout: time.Minute,
		Observe: func(ctx context.Context, _ executor.Input) (executor.Observation, error) {
			v, err := r.Store.RemoteResult(ctx, op.ID)
			if errors.Is(err, store.ErrNotFound) {
				return executor.Absent, nil
			}
			if err != nil {
				return executor.Unknown, err
			}
			if v.Phase == "failed" {
				return executor.Conflict, &executor.SettledFailure{Code: v.ErrorCode}
			}
			if v.Phase == "completed" {
				return executor.Satisfied, nil
			}
			return executor.Absent, nil
		},
		Apply: func(ctx context.Context, _ executor.Input) error {
			if err := r.Store.SetRemoteResult(ctx, op.ID, "running", ""); err != nil {
				return err
			}
			err := r.connectDestination(ctx, d, op.Generation)
			save, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err != nil {
				return r.Store.SetRemoteResult(save, op.ID, "failed", remoteCode(err))
			}
			return r.Store.SetRemoteResult(save, op.ID, "completed", "")
		}}}}, nil
}
func (r *Runtime) connectDestination(ctx context.Context, d *spec.BackupDestination, g uint64) error {
	if r.Remote == nil {
		return remote.ErrVersion
	}
	session, err := r.Remote.Open(ctx, d.Spec)
	if err != nil {
		return err
	}
	defer session.Close()
	expected, err := r.Store.DestinationRepository(ctx, d.Metadata.ID, g)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if expected == "" {
		previous, hash, err := r.Store.PreviousDestination(ctx, d.Metadata.ID, g)
		if err != nil {
			return err
		}
		if hash != "" {
			doc, err := r.Store.Generation(ctx, state.ResourceRef{Kind: spec.KindBackupDestination, ID: d.Metadata.ID}, previous)
			if err != nil {
				return err
			}
			old, err := decodeDestination(doc)
			if err != nil {
				return err
			}
			if old.Spec.URL == d.Spec.URL {
				expected = hash
			}
		}
	}
	actual, err := session.Repository(ctx, expected == "")
	if err != nil {
		return err
	}
	if expected != "" && actual != expected {
		return fault("repository_identity_changed")
	}
	return r.Store.RecordDestination(ctx, d.Metadata.ID, g, actual)
}
func (r *Runtime) openDestination(ctx context.Context, id string, g uint64) (*remote.Session, error) {
	if r.Remote == nil {
		return nil, remote.ErrVersion
	}
	raw, err := r.Store.Generation(ctx, state.ResourceRef{Kind: spec.KindBackupDestination, ID: id}, g)
	if err != nil {
		return nil, err
	}
	d, err := decodeDestination(raw)
	if err != nil {
		return nil, err
	}
	expected, err := r.Store.DestinationRepository(ctx, id, g)
	if err != nil {
		return nil, fault("destination_not_applied")
	}
	session, err := r.Remote.Open(ctx, d.Spec)
	if err != nil {
		return nil, err
	}
	actual, err := session.Repository(ctx, false)
	if err == nil && actual != expected {
		err = fault("repository_identity_changed")
	}
	if err != nil {
		session.Close()
		return nil, err
	}
	return session, nil
}
func (r *Runtime) deliveryPlan(op state.Operation, _ json.RawMessage) (executor.Plan, error) {
	return executor.Plan{Version: "restic-delivery-v1", Steps: []executor.Step{{Name: "deliver-snapshot", Timeout: 5 * time.Minute,
		Observe: func(ctx context.Context, _ executor.Input) (executor.Observation, error) {
			v, err := r.Store.Delivery(ctx, op.ID)
			if err != nil {
				return executor.Unknown, err
			}
			switch v.Phase {
			case "pending":
				return executor.Absent, nil
			case "uploading":
				return executor.Recovering, nil
			case "completed":
				return executor.Satisfied, nil
			case "failed":
				return executor.Conflict, &executor.SettledFailure{Code: v.ErrorCode}
			}
			return executor.Conflict, fault("invalid_delivery_state")
		},
		Apply: func(ctx context.Context, _ executor.Input) error { return r.runDelivery(ctx, op) },
	}}}, nil
}
func (r *Runtime) savedManifest(ctx context.Context, source string) (string, backup.Manifest, error) {
	var empty backup.Manifest
	b, err := r.Store.LocalBackup(ctx, source)
	if err != nil || b.Phase != "ready" || !b.StagingReady {
		return "", empty, fault("backup_not_ready")
	}
	op, err := r.Store.Operation(ctx, source)
	if err != nil {
		return "", empty, err
	}
	base := r.backupPath(source, ".ready")
	if privatefs.CheckPath(base, true) != nil {
		return "", empty, backup.ErrUnsafe
	}
	m, err := backup.ReadManifest(filepath.Join(base, "manifest.json"))
	if err != nil {
		return "", empty, err
	}
	doc, err := r.Store.Generation(ctx, op.Resource, op.Generation)
	if err != nil {
		return "", empty, err
	}
	d, err := decode(op, doc)
	if err != nil || !backupScope(d.n) {
		return "", empty, backup.ErrManifest
	}
	if m.OperationID != source || m.NepodID != op.Resource.ID || m.Generation != op.Generation || string(m.Document) != string(doc) || b.CapturedAt == nil || !m.CapturedAt.Equal(*b.CapturedAt) {
		return "", empty, backup.ErrManifest
	}
	return base, m, nil
}
func (r *Runtime) deliveryWork(id string) string {
	return filepath.Join(r.Root, "remote-work", "delivery-"+id)
}
func (r *Runtime) clearDeliveryWork(id string) error {
	base := filepath.Join(r.Root, "remote-work")
	if err := privatefs.Directory(base); err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll("delivery-" + id)
}
func (r *Runtime) verifyDelivered(ctx context.Context, session *remote.Session, snapshot string, op state.Operation, m backup.Manifest) error {
	if err := r.clearDeliveryWork(op.ID); err != nil {
		return err
	}
	dir := r.deliveryWork(op.ID)
	if err := session.Fetch(ctx, snapshot, dir); err != nil {
		return err
	}
	got, err := backup.ReadManifest(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	original, _ := json.Marshal(m)
	restored, _ := json.Marshal(got)
	if string(original) != string(restored) {
		return backup.ErrIntegrity
	}
	return nil
}
func (r *Runtime) runDelivery(ctx context.Context, op state.Operation) error {
	v, err := r.Store.Delivery(ctx, op.ID)
	if err != nil {
		return err
	}
	if v.Phase == "completed" || v.Phase == "failed" {
		return nil
	}
	recovery := v.Phase == "uploading"
	if !recovery {
		if err = r.Store.SetDelivery(ctx, op.ID, "uploading", "", ""); err != nil {
			return err
		}
	}
	work, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	snapshot, transferErr := r.transfer(work, op, v, recovery)
	// Failed recovery is settled too: the durable retry job probes for the same
	// tag on its next attempt before it may upload anything.
	save, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if cleanupErr := r.clearDeliveryWork(op.ID); cleanupErr != nil {
		return cleanupErr
	}
	if transferErr != nil {
		return r.Store.SetDelivery(save, op.ID, "failed", "", remoteCode(transferErr))
	}
	return r.Store.SetDelivery(save, op.ID, "completed", snapshot, "")
}
func (r *Runtime) transfer(ctx context.Context, op state.Operation, v store.DeliveryView, recovery bool) (string, error) {
	base, m, err := r.savedManifest(ctx, v.BackupOperationID)
	if err != nil {
		return "", err
	}
	if err = backup.CopyVerified(ctx, filepath.Join(base, "data"), "", m, 1<<62); err != nil {
		return "", err
	}
	session, err := r.openDestination(ctx, op.Resource.ID, op.Generation)
	if err != nil {
		return "", err
	}
	defer session.Close()
	tag := fmt.Sprintf("union:%s:%s:%s:%d", r.Owner, v.BackupOperationID, op.Resource.ID, op.Generation)
	snapshots, err := session.Snapshots(ctx, tag)
	if err != nil {
		return "", err
	}
	for _, snapshot := range snapshots {
		if err = r.verifyDelivered(ctx, session, snapshot.ID, op, m); err == nil {
			return snapshot.ID, nil
		}
		if !errors.Is(err, backup.ErrManifest) && !errors.Is(err, backup.ErrIntegrity) && !errors.Is(err, backup.ErrUnsafe) {
			return "", err
		}
	}
	if recovery {
		return "", fault("delivery_interrupted")
	}
	if err = backup.VerifyRecovery(ctx, base, m); err != nil {
		return "", err
	}
	snapshot, err := session.Upload(ctx, base, r.Owner, tag, m.CapturedAt, "union-nepod:"+m.NepodID, "union-owner:"+r.Owner)
	if err != nil {
		return "", err
	}
	if r.deliveryHook != nil {
		if err = r.deliveryHook("uploaded"); err != nil {
			return "", err
		}
	}
	if err = r.verifyDelivered(ctx, session, snapshot, op, m); err != nil {
		return "", err
	}
	return snapshot, nil
}
