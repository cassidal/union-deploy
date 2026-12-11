package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

func destinationDocument(id string) []byte {
	raw, _ := json.Marshal(&spec.BackupDestination{APIVersion: spec.APIVersion, Kind: spec.KindBackupDestination, Metadata: spec.Metadata{ID: id}, Spec: spec.BackupDestinationSpec{URL: "https://example.test/vault", CACertSecret: "ca", UsernameSecret: "user", PasswordSecret: "password", RepositoryKeySecret: "key"}})
	return raw
}
func TestDeliveryAdmissionAndIndependentOperations(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	b := readyBackupFixture(t, s)
	for _, id := range []string{"backup-b", "backup-c"} {
		op, err := s.Accept(ctx, id, 0, destinationDocument(id))
		if err != nil {
			t.Fatal(err)
		}
		finishFixture(t, s, op)
		if err = s.RecordDestination(ctx, id, 1, strings.Repeat("a", 64)); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.AcceptDelivery(ctx, "deliver-b", "backup-b", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AcceptDelivery(ctx, "deliver-c", "backup-c", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Resource == second.Resource {
		t.Fatal("destinations share one lock")
	}
	retry, err := s.AcceptDelivery(ctx, "deliver-b", "backup-b", 1, b.ID)
	if err != nil || retry.ID != first.ID {
		t.Fatal(err)
	}
	if _, err = s.AcceptDelivery(ctx, "deliver-b", "backup-c", 1, b.ID); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	first, err = s.Move(ctx, first.ID, 0, Claim, strings.Repeat("a", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	second, err = s.Move(ctx, second.ID, 0, Claim, strings.Repeat("a", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal("B lock blocked C", err)
	}
	if err = s.SetDelivery(ctx, first.ID, "uploading", "", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.SetDelivery(ctx, first.ID, "failed", "", "offline"); err != nil {
		t.Fatal(err)
	}
	if err = s.SetDelivery(ctx, second.ID, "completed", strings.Repeat("b", 64), ""); err != nil {
		t.Fatal(err)
	}
	view, err := s.OperationView(ctx, b.ID)
	if err != nil || len(view.Backup.Deliveries) != 2 {
		t.Fatal(view, err)
	}
	if view.Backup.Deliveries[0].SnapshotID != "" || view.Backup.Deliveries[1].SnapshotID == "" {
		t.Fatal("delivery results mixed")
	}
}
func TestBackupFinishEnqueuesPolicyExactlyOnce(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	for _, id := range []string{"backup-b", "backup-c"} {
		op, err := s.Accept(ctx, id, 0, destinationDocument(id))
		if err != nil {
			t.Fatal(err)
		}
		finishFixture(t, s, op)
	}
	var doc map[string]any
	json.Unmarshal(resourceDocument(t), &doc)
	doc["spec"].(map[string]any)["backup"] = map[string]any{"method": "stop-and-copy", "every": "30m", "destinations": []string{"backup-b", "backup-c"}}
	raw, _ := json.Marshal(doc)
	op, err := s.Accept(ctx, "apply", 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	b, err := s.AcceptBackup(ctx, "backup", "vault", 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err = s.Move(ctx, b.ID, 0, Claim, strings.Repeat("a", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetBackup(ctx, b.ID, "copying", "container", "", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.SetBackup(ctx, b.ID, "ready", "container", "", &now)
	for _, action := range []ExecutionAction{Intent, StepDone, Finish} {
		b, err = s.Move(ctx, b.ID, b.Revision, action, strings.Repeat("a", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.Move(ctx, b.ID, b.Revision, Finish, "", "fixture", "", time.Time{}); !errors.Is(err, ErrOperationConflict) {
		t.Fatal(err)
	}
	view, err := s.OperationView(ctx, b.ID)
	if err != nil || len(view.Backup.Deliveries) != 2 {
		t.Fatal(err, view)
	}
}
func TestRemoteRestoreFreezesSource(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	readyBackupFixture(t, s)
	op, err := s.Accept(ctx, "dest", 0, destinationDocument("backup-b"))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	source := RemoteRestoreSource{DestinationID: "backup-b", Generation: 1, SnapshotID: strings.Repeat("b", 64)}
	restore, err := s.AcceptRemoteRestore(ctx, "restore-remote", "vault", 1, source)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.OperationView(ctx, restore.ID)
	if err != nil || v.Restore.BackupOperationID != "" || v.Restore.DestinationID != "backup-b" || v.Restore.SnapshotID != source.SnapshotID {
		t.Fatal(v, err)
	}
	newer, err := s.Accept(ctx, "new-dest", 1, destinationDocument("backup-b"))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, newer)
	retry, err := s.AcceptRemoteRestore(ctx, "restore-remote", "vault", 1, source)
	if err != nil || retry.ID != restore.ID {
		t.Fatal(err)
	}
	source.Generation = 2
	if _, err = s.AcceptRemoteRestore(ctx, "restore-remote", "vault", 1, source); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	if _, err = s.AcceptRemoteRestore(ctx, "stale", "vault", 2, source); !errors.Is(err, ErrGenerationConflict) {
		t.Fatal(err)
	}
}
func TestRepositoryReconcileUsesSeparateResourceNamespace(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	repo := spec.BackupRepository{APIVersion: spec.APIVersion, Kind: spec.KindBackupRepository, Metadata: spec.Metadata{ID: "vault"}, Spec: spec.BackupRepositorySpec{Listen: "0.0.0.0:8443", QuotaBytes: 1 << 20, AppendOnly: true, TLSCertSecret: "cert", TLSKeySecret: "key", HTPasswdSecret: "auth"}}
	raw, _ := json.Marshal(repo)
	op, err := s.Accept(ctx, "repo", 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	ok, err := s.EnqueueRepositoryReconcile(ctx, "vault", 1, time.Now())
	if err != nil || !ok {
		t.Fatal(err)
	}
	pending, err := s.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].Resource.Kind != spec.KindBackupRepository {
		t.Fatal(pending, err)
	}
	held, _ := s.Maintenance(ctx, state.ResourceRef{Kind: spec.KindNepod, ID: "vault"})
	if held != nil {
		t.Fatal("cross-kind lock")
	}
}

func TestMigrationV6PreservesActiveRestoreAndEvents(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	if err = migrate(ctx, db, migrations()[:6]); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	b := readyBackupFixture(t, s)
	op := state.Operation{ID: "op-old-restore", Resource: vaultRef, Generation: 1}
	if _, err = db.Exec("INSERT INTO operations(id,request_id,kind,resource_id,generation,type,status,created_at,updated_at) VALUES(?, 'old-restore','Nepod','vault',1,'restore','queued',1,1)", op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO operation_execution(operation_id) VALUES(?)", op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO local_restores(operation_id,backup_operation_id,phase,updated_at) VALUES(?,?,'pending',1)", op.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	op, err = s.Move(ctx, op.ID, 0, Claim, strings.Repeat("a", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	// Seed the old schema directly: the current reader expects schema 7.
	if _, err = db.Exec("UPDATE local_restores SET phase='checking',container_id='candidate' WHERE operation_id=?", op.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO restore_events(operation_id,phase,error_code,recorded_at) VALUES(?,'checking','',1)", op.ID); err != nil {
		t.Fatal(err)
	}
	if err = migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	view, err := s.LocalRestore(ctx, op.ID)
	if err != nil || view.Phase != "checking" || view.ContainerID != "candidate" || view.BackupOperationID != b.ID || view.DestinationID != "" {
		t.Fatal(view, err)
	}
	var phase string
	if err = db.QueryRow("SELECT phase FROM restore_events WHERE operation_id=? ORDER BY sequence DESC LIMIT 1", op.ID).Scan(&phase); err != nil || phase != "checking" {
		t.Fatal(phase, err)
	}
	held, err := s.Maintenance(ctx, op.Resource)
	if err != nil || held == nil {
		t.Fatal("lost restore lock", err)
	}
	rows, err := db.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("broken foreign keys")
	}
}
