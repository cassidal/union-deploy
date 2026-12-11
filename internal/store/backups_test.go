package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uniondeploy/internal/state"
)

func TestBackupAdmissionIdempotencyAndGeneration(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	doc := resourceDocument(t)
	op, err := s.Accept(ctx, "apply", 0, doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcceptBackup(ctx, "backup", "vault", 1); !errors.Is(err, ErrNotApplied) {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	b, err := s.AcceptBackup(ctx, "backup", "vault", 1)
	if err != nil || b.Type != "backup" || b.Generation != 1 {
		t.Fatal(b, err)
	}
	if _, err = s.AcceptBackup(ctx, "other", "vault", 1); !errors.Is(err, ErrNotApplied) {
		t.Fatal("duplicate queued backup", err)
	}
	newer, err := s.Accept(ctx, "new", 1, doc)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.AcceptBackup(ctx, "backup", "vault", 1)
	if err != nil || retry.ID != b.ID {
		t.Fatal("retry lost identity", err)
	}
	if _, err = s.AcceptBackup(ctx, "apply", "vault", 1); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal("request namespace", err)
	}
	if _, err = s.AcceptBackup(ctx, "backup", "vault", 2); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	if _, err = s.AcceptBackup(ctx, "stale", "vault", 1); !errors.Is(err, ErrGenerationConflict) {
		t.Fatal(err)
	}
	if _, err = s.Move(ctx, b.ID, 0, Supersede, "", "superseded", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, newer)
	resource, err := s.Resource(ctx, state.ResourceRef{Kind: "Nepod", ID: "vault"})
	if err != nil || resource.AppliedGeneration != 2 {
		t.Fatal(resource, err)
	}
}

func TestMigrationV4PreservesOwnerAndActiveExecution(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "migration.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if err = migrate(ctx, db, migrations()[:4]); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	owner, err := s.RuntimeOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	op, err := s.Accept(ctx, "original", 0, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	op, err = s.Move(ctx, op.ID, op.Revision, Claim, strings.Repeat("c", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err = migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	again, err := s.RuntimeOwner(ctx)
	if err != nil || again != owner {
		t.Fatal("owner changed", err)
	}
	view, err := s.OperationView(ctx, op.ID)
	if err != nil || view.Operation != op || view.Backup != nil {
		t.Fatal("migration changed operation", err)
	}
	held, err := s.Maintenance(ctx, op.Resource)
	if err != nil || held == nil || held.OperationID != op.ID {
		t.Fatal("migration lost maintenance", err)
	}
}

func TestMigrationV8TreatsUncertainStopsConservatively(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err = migrate(ctx, db, migrations()[:8]); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	b := readyBackupFixture(t, s)
	if _, err = db.Exec("UPDATE local_backups SET phase='copying',stop_confirmed=0 WHERE operation_id=?", b.ID); err != nil {
		t.Fatal(err)
	}
	if err = migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	v, err := s.LocalBackup(ctx, b.ID)
	if err != nil || !v.StopRequested || v.StopConfirmed || v.Phase != "copying" {
		t.Fatal(v, err)
	}
}
