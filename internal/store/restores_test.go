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

	"uniondeploy/internal/state"
)

func readyBackupFixture(t *testing.T, s *Store) state.Operation {
	t.Helper()
	ctx := context.Background()
	var doc map[string]any
	json.Unmarshal(resourceDocument(t), &doc)
	delete(doc["spec"].(map[string]any), "backup")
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
	b, err = s.Move(ctx, b.ID, b.Revision, Claim, strings.Repeat("b", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	// Seed historical schemas directly: current runtime requires schema 9.
	now := time.Now().UTC()
	if _, err = s.db.ExecContext(ctx, "UPDATE local_backups SET phase='ready',container_id='container',captured_at=?,updated_at=? WHERE operation_id=?", now.UnixNano(), now.UnixNano(), b.ID); err != nil {
		t.Fatal(err)
	}

	for _, action := range []ExecutionAction{Intent, StepDone, Finish} {
		b, err = s.Move(ctx, b.ID, b.Revision, action, strings.Repeat("b", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b
}
func TestRestoreAdmissionAndSupersession(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	b := readyBackupFixture(t, s)
	if _, err := s.AcceptRestore(ctx, "restore", "vault", 1, "missing"); !errors.Is(err, ErrBackupNotReady) {
		t.Fatal(err)
	}
	if _, err := s.AcceptRestore(ctx, "backup", "vault", 1, b.ID); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	if _, err := s.AcceptRestore(ctx, "stale", "vault", 2, b.ID); !errors.Is(err, ErrGenerationConflict) {
		t.Fatal(err)
	}
	op, err := s.AcceptRestore(ctx, "restore", "vault", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetRestore(ctx, op.ID, "copying", "", ""); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("phase written without maintenance", err)
	}
	if _, err = s.AcceptRestore(ctx, "busy", "vault", 1, b.ID); !errors.Is(err, ErrNotApplied) {
		t.Fatal(err)
	}
	if _, err = s.AcceptRestore(ctx, "restore", "vault", 1, "different"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	newer, err := s.Accept(ctx, "newer", 1, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.AcceptRestore(ctx, "restore", "vault", 1, b.ID)
	if err != nil || retry.ID != op.ID {
		t.Fatal(err)
	}
	if _, err = s.Move(ctx, op.ID, op.Revision, Supersede, "", "superseded", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	v, err := s.OperationView(ctx, op.ID)
	if err != nil || v.Restore.Phase != "failed" || v.Restore.ErrorCode != "restore_superseded" {
		t.Fatal(v, err)
	}
	finishFixture(t, s, newer)
	// A backup of an older immutable generation remains a valid restore source.
	if _, err = s.AcceptRestore(ctx, "older-source", "vault", 2, b.ID); err != nil {
		t.Fatal(err)
	}
}
func TestMigrationV5PreservesReadyBackup(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err = migrate(ctx, db, migrations()[:5]); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	b := readyBackupFixture(t, s)
	var captured int64
	if err = db.QueryRow("SELECT captured_at FROM local_backups WHERE operation_id=?", b.ID).Scan(&captured); err != nil {
		t.Fatal(err)
	}
	if err = migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	after, err := s.LocalBackup(ctx, b.ID)
	if err != nil || after.Phase != "ready" || after.Directory != "staging/"+b.ID+".ready" || after.CapturedAt.UnixNano() != captured || !after.StopRequested {
		t.Fatal(after, err)
	}
	if _, err = s.AcceptRestore(ctx, "restore", "vault", 1, b.ID); err != nil {
		t.Fatal(err)
	}
}
