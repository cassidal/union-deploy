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

func TestExecutionTransitionIsAtomicAndFenced(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	op, err := s.Accept(ctx, "first", 0, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	// Fail the last write, after maintenance, checkpoint and journal writes.
	if _, err := s.db.Exec(`CREATE TRIGGER fail_execution BEFORE UPDATE ON operations BEGIN SELECT RAISE(ABORT,'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Move(ctx, op.ID, 0, Claim, strings.Repeat("a", 64), "claimed", "", time.Time{}); err == nil {
		t.Fatal("fault did not fail")
	}
	held, _ := s.Maintenance(ctx, op.Resource)
	execution, _ := s.Execution(ctx, op.ID)
	steps, _ := s.Steps(ctx, op.ID)
	if held != nil || execution.Phase != "queued" || len(steps) != 0 {
		t.Fatal("partial execution transition committed")
	}
	s.db.Exec("DROP TRIGGER fail_execution")
	claimed, err := s.Move(ctx, op.ID, 0, Claim, strings.Repeat("a", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Move(ctx, op.ID, 0, Intent, "", "effect", "", time.Time{}); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("stale revision accepted")
	}
	if _, err := s.Advance(ctx, op.ID, claimed.Revision, state.Completed, "done", ""); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("low-level API bypassed checkpoint")
	}
	newer, err := s.Accept(ctx, "newer", 1, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Move(ctx, newer.ID, 0, Claim, strings.Repeat("b", 64), "claimed", "", time.Time{}); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("new generation bypassed maintenance")
	}
	if _, err := s.Advance(ctx, newer.ID, 0, state.Running, "effect", ""); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("low-level API bypassed maintenance")
	}
}

func TestMigrationV2PreservesJournalAndFencesLegacyRunning(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "migration.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if err := migrate(ctx, db, migrations()[:2]); err != nil {
		t.Fatal(err)
	}
	statements := []string{
		`INSERT INTO resources VALUES('Nepod','vault',2,0,1,1)`,
		`INSERT INTO resource_generations VALUES('Nepod','vault',1,x'7b7d',1),('Nepod','vault',2,x'7b7d',2)`,
		`INSERT INTO operations(id,request_id,kind,resource_id,generation,type,status,revision,created_at,updated_at) VALUES('op-old','old','Nepod','vault',1,'apply','running',1,1,1),('op-new','new','Nepod','vault',2,'apply','queued',0,2,2)`,
		`INSERT INTO operation_steps VALUES('op-old',1,'creating-container','running','',1)`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	if err := s.PrepareRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := s.Execution(ctx, "op-old")
	if err != nil || checkpoint.Phase != "blocked" || checkpoint.ErrorCode != "legacy_recovery_required" {
		t.Fatalf("legacy recovery: %+v %v", checkpoint, err)
	}
	m, err := s.Maintenance(ctx, vaultRef)
	if err != nil || m == nil || m.OperationID != "op-old" {
		t.Fatal("legacy effect unfenced")
	}
	steps, err := s.Steps(ctx, "op-old")
	if err != nil || len(steps) != 1 || steps[0].Name != "creating-container" {
		t.Fatal("migration lost journal")
	}
	runnable, err := s.Runnable(ctx, time.Now(), 10)
	if err != nil || len(runnable) != 0 {
		t.Fatal("new generation can bypass legacy uncertainty")
	}
}

func TestOperationViewBoundsJournal(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	op, err := s.Accept(ctx, "create", 0, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 205; i++ {
		op, err = s.Advance(ctx, op.ID, op.Revision, state.Running, "checking", "")
		if err != nil {
			t.Fatal(err)
		}
	}
	view, err := s.OperationView(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !view.StepsTruncated || len(view.Steps) != 200 || view.Steps[0].Sequence != 6 || view.Steps[199].Sequence != 205 {
		t.Fatal("journal response is not bounded and ordered")
	}
}
