package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"uniondeploy/internal/state"
)

func finishFixture(t *testing.T, s *Store, op state.Operation) {
	t.Helper()
	var err error
	for _, action := range []ExecutionAction{Claim, Intent, StepDone, Finish} {
		op, err = s.Move(context.Background(), op.ID, op.Revision, action, strings.Repeat("a", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
}
func TestReconcileFenceBudgetAndPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openStore(t, dir)
	doc := resourceDocument(t)
	op, err := s.Accept(ctx, "initial", 0, doc)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.EnqueueReconcile(ctx, "vault", 1, time.Now()); err != nil || ok {
		t.Fatal("repaired before apply", err)
	}
	finishFixture(t, s, op)
	now := time.Now()
	for attempt := 0; attempt < 3; attempt++ {
		var wg sync.WaitGroup
		var mu sync.Mutex
		count := 0
		for range 8 {
			wg.Go(func() {
				ok, err := s.EnqueueReconcile(ctx, "vault", 1, now)
				if err != nil {
					t.Error(err)
				}
				if ok {
					mu.Lock()
					count++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if count != 1 {
			t.Fatalf("created %d concurrent repairs", count)
		}
		ops, err := s.Pending(ctx)
		if err != nil || len(ops) != 1 || ops[0].Type != "reconcile" {
			t.Fatalf("%+v %v", ops, err)
		}
		finishFixture(t, s, ops[0])
		if attempt < 2 {
			if ok, err := s.EnqueueReconcile(ctx, "vault", 1, now); err != nil || ok {
				t.Fatal("cooldown bypassed", err)
			}
		}
		now = now.Add(time.Minute)
	}
	owner, _ := s.RuntimeOwner(ctx)
	s.Close()
	s = openStore(t, dir)
	again, _ := s.RuntimeOwner(ctx)
	if owner != again || len(owner) != 32 {
		t.Fatal("identity changed")
	}
	if ok, err := s.EnqueueReconcile(ctx, "vault", 1, now.Add(time.Hour)); ok || !errors.Is(err, ErrRepairLimit) {
		t.Fatal("budget reset", err)
	}
	next, err := s.Accept(ctx, "new", 1, doc)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.EnqueueReconcile(ctx, "vault", 1, now); ok || err != nil {
		t.Fatal("stale observation accepted", err)
	}
	finishFixture(t, s, next)
	if ok, err := s.EnqueueReconcile(ctx, "vault", 2, now); !ok || err != nil {
		t.Fatal("new generation budget", err)
	}
}
func TestRuntimeObservationCannotOverwriteNewGeneration(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	doc := resourceDocument(t)
	if _, err := s.Accept(ctx, "one", 0, doc); err != nil {
		t.Fatal(err)
	}
	s.ObserveRuntime(ctx, "vault", RuntimeObservation{Generation: 1, State: "running", Health: "healthy", ObservedAt: time.Now()})
	if _, err := s.Accept(ctx, "two", 1, doc); err != nil {
		t.Fatal(err)
	}
	s.ObserveRuntime(ctx, "vault", RuntimeObservation{Generation: 2, State: "pending", Health: "unknown", ObservedAt: time.Now()})
	s.ObserveRuntime(ctx, "vault", RuntimeObservation{Generation: 1, State: "running", Health: "healthy", ObservedAt: time.Now()})
	o, err := s.RuntimeObservation(ctx, "vault")
	if err != nil || o.Generation != 2 || o.State != "pending" {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestReconcileHonorsMaintenanceAndRollsBackBudget(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	op, err := s.Accept(ctx, "initial", 0, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	// A future backup can hold maintenance even with no pending apply.
	if _, err := s.db.Exec(`INSERT INTO resource_maintenance VALUES('Nepod','vault',?,1,'backup')`, op.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.EnqueueReconcile(ctx, "vault", 1, time.Now()); err != nil || ok {
		t.Fatal("maintenance bypassed", err)
	}
	if _, err := s.db.Exec("DELETE FROM resource_maintenance"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_budget BEFORE INSERT ON reconcile_budget BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.EnqueueReconcile(ctx, "vault", 1, time.Now()); err == nil || ok {
		t.Fatal("failed commit accepted")
	}
	ops, err := s.Pending(ctx)
	if err != nil || len(ops) != 0 {
		t.Fatal("partial repair committed", err)
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_budget"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.EnqueueReconcile(ctx, "vault", 1, time.Now()); err != nil || !ok {
		t.Fatal("budget consumed by rollback", err)
	}
}
func TestMigrationV3PreservesExecutionAndAddsRuntimeIdentity(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "migration.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if err = migrate(ctx, db, migrations()[:3]); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	op, err := s.Accept(ctx, "old", 0, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	op, err = s.Move(ctx, op.ID, op.Revision, Claim, strings.Repeat("b", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.OperationView(ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	after, err := s.OperationView(ctx, op.ID)
	if err != nil || before.Operation != after.Operation || before.Execution.PlanID != after.Execution.PlanID || len(before.Steps) != len(after.Steps) {
		t.Fatal("migration changed execution", err)
	}
	held, err := s.Maintenance(ctx, op.Resource)
	if err != nil || held == nil || held.OperationID != op.ID {
		t.Fatal("migration lost maintenance", err)
	}
	owner, err := s.RuntimeOwner(ctx)
	if err != nil || len(owner) != 32 {
		t.Fatal("identity", err)
	}
	if err = migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	again, _ := s.RuntimeOwner(ctx)
	if owner != again {
		t.Fatal("identity not stable")
	}
}
