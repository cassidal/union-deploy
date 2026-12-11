package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

var vaultRef = state.ResourceRef{Kind: spec.KindNepod, ID: "vault"}

func resourceDocument(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../../examples/vaultwarden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	b, err = json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func openStore(t *testing.T, dir string) *Store {
	t.Helper()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestAcceptAtomicRetryAndImmutableGenerations(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openStore(t, dir)
	doc := resourceDocument(t)
	op, err := s.Accept(ctx, "req-1", 0, doc)
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := s.Schedule(ctx, vaultRef)
	if err != nil || !schedule.Enabled || schedule.Every != 30*time.Minute {
		t.Fatalf("schedule: %+v %v", schedule, err)
	}
	changed := bytes.Replace(doc, []byte(`"state":"running"`), []byte(`"state":"suspended"`), 1)
	op2, err := s.Accept(ctx, "req-2", 1, changed)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, dir)
	// Original request retry succeeds even though the current generation is 2.
	retry, err := s.Accept(ctx, "req-1", 0, doc)
	if err != nil || retry.ID != op.ID || retry.Generation != 1 {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if _, err := s.Accept(ctx, "req-1", 0, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected idempotency conflict: %v", err)
	}
	if _, err := s.Accept(ctx, "req-stale", 0, doc); !errors.Is(err, ErrGenerationConflict) {
		t.Fatalf("expected generation conflict: %v", err)
	}
	r, err := s.Resource(ctx, vaultRef)
	if err != nil || r.Generation != 2 || r.AppliedGeneration != 0 {
		t.Fatalf("resource: %+v %v", r, err)
	}
	original, err := s.Generation(ctx, vaultRef, 1)
	if err != nil || !bytes.Equal(original, doc) {
		t.Fatal("original generation changed", err)
	}
	schedule2, err := s.Schedule(ctx, vaultRef)
	if err != nil || schedule2.Enabled || !schedule2.NextRunAt.Equal(schedule.NextRunAt) || schedule2.Generation != 2 {
		t.Fatalf("schedule: %+v %v", schedule2, err)
	}
	pending, err := s.Pending(ctx)
	if err != nil || len(pending) != 2 || pending[1].ID != op2.ID {
		t.Fatalf("pending: %+v %v", pending, err)
	}
	stats, err := s.Stats(ctx)
	if err != nil || stats.Resources != 1 || stats.Queued != 2 {
		t.Fatalf("stats: %+v %v", stats, err)
	}
}

func TestTransactionRollbackAfterPartialAccept(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	// Fail after resources, generations, operation and request were inserted.
	_, err := s.db.Exec(`CREATE TRIGGER fail_schedule BEFORE INSERT ON schedules BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accept(ctx, "req-rollback", 0, resourceDocument(t)); err == nil {
		t.Fatal("injected write failure ignored")
	}
	for _, table := range []string{"resources", "resource_generations", "operations", "requests", "schedules"} {
		var count int
		if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("partial transaction in %s: %d %v", table, count, err)
		}
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_schedule"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accept(ctx, "req-rollback", 0, resourceDocument(t)); err != nil {
		t.Fatal("retry after rollback", err)
	}
}

func TestConcurrentGenerationAndDuplicateRequests(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	doc := resourceDocument(t)
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Accept(ctx, fmt.Sprintf("req-%d", i), 0, doc)
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else if !errors.Is(err, ErrGenerationConflict) {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatalf("expected one accepted write, got %d", success)
	}
	results = make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := s.Accept(ctx, "req-repeated", 1, doc); results <- err }()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	stats, err := s.Stats(ctx)
	if err != nil || stats.Queued != 2 {
		t.Fatalf("duplicate operations: %+v %v", stats, err)
	}
}

func TestOperationJournalAndOneRunningPerResource(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	doc := resourceDocument(t)
	op, _ := s.Accept(ctx, "req-a", 0, doc)
	next, err := s.Accept(ctx, "req-b", 1, doc)
	if err != nil {
		t.Fatal(err)
	}
	running, err := s.Advance(ctx, op.ID, 0, state.Running, "creating-container", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Advance(ctx, next.ID, 0, state.Running, "creating-container", ""); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("concurrent mutation allowed: %v", err)
	}
	if _, err := s.Advance(ctx, op.ID, 0, state.Completed, "ready", ""); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("stale revision accepted: %v", err)
	}
	if _, err := s.Advance(ctx, op.ID, running.Revision, state.Completed, "ready", ""); err != nil {
		t.Fatal(err)
	}
	r, err := s.Resource(ctx, vaultRef)
	if err != nil || r.Generation != 2 || r.AppliedGeneration != 1 {
		t.Fatalf("wrong observed generation: %+v %v", r, err)
	}
	steps, err := s.Steps(ctx, op.ID)
	if err != nil || len(steps) != 2 || steps[0].Status != state.Running || steps[1].Status != state.Completed {
		t.Fatalf("steps: %+v %v", steps, err)
	}
	if _, err := s.Advance(ctx, op.ID, 2, state.Running, "again", ""); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("terminal operation restarted")
	}
	if _, err := s.Advance(ctx, next.ID, 0, state.Running, "creating-container", ""); err != nil {
		t.Fatal(err)
	}
}

func TestPrivatePathsLockAndMissingDatabase(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	if _, err := Open(context.Background(), dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second owner: %v", err)
	}
	for _, name := range []string{"state.db", "agent.lock", "initialized"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("file permissions %s: %v", name, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "state.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), dir); !errors.Is(err, ErrMissingDatabase) {
		t.Fatalf("missing DB silently reset: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db")); !os.IsNotExist(err) {
		t.Fatal("missing DB recreated")
	}
	unsafe := filepath.Join(t.TempDir(), "unsafe")
	if err := os.Mkdir(unsafe, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), unsafe); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("unsafe permissions accepted: %v", err)
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), link); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("symlink accepted: %v", err)
	}
}

func TestOlderGenerationCannotRunAfterNewerWasApplied(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	doc := resourceDocument(t)
	older, err := s.Accept(ctx, "req-older", 0, doc)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := s.Accept(ctx, "req-newer", 1, doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Advance(ctx, newer.ID, 0, state.Running, "applying", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Advance(ctx, newer.ID, 1, state.Completed, "ready", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Advance(ctx, older.ID, 0, state.Running, "applying", ""); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("old generation was allowed to replace new: %v", err)
	}
}

func TestMigrationAtomicityAndVersionChecks(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "migration.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	all := migrations()
	if err := migrate(ctx, db, all[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO resources VALUES ('Nepod','kept',1,0,1,1)"); err != nil {
		t.Fatal(err)
	}
	broken := append([]migration{}, all[:1]...)
	broken = append(broken, migration{2, "CREATE TABLE must_rollback (id INTEGER); INVALID SQL"})
	if err := migrate(ctx, db, broken); err == nil {
		t.Fatal("bad migration accepted")
	}
	var version, count int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatal("schema version changed on failure", err)
	}
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='must_rollback'").Scan(&count); err != nil || count != 0 {
		t.Fatal("partial DDL committed", err)
	}
	if err := migrate(ctx, db, all); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM resources WHERE id='kept'").Scan(&count); err != nil || count != 1 {
		t.Fatal("migration lost resource", err)
	}
	if _, err := db.Exec("UPDATE schema_migrations SET checksum='changed' WHERE version=1"); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, all); !errors.Is(err, ErrSchema) {
		t.Fatalf("changed migration accepted: %v", err)
	}
}

func TestDamagedAndNewerDatabaseAreNotReset(t *testing.T) {
	for _, mode := range []string{"future", "corrupt", "empty-schema"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			s := openStore(t, dir)
			if mode == "future" {
				if _, err := s.db.Exec("PRAGMA user_version=999"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "state.db")
			if mode == "corrupt" {
				if err := os.WriteFile(file, []byte("corrupt and preserve me"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "empty-schema" {
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0600)
				if err != nil {
					t.Fatal(err)
				}
				f.Close()
				db, err := sql.Open("sqlite", file)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("VACUUM"); err != nil {
					t.Fatal(err)
				}
				db.Close()
			}
			before, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if opened, err := Open(context.Background(), dir); err == nil {
				opened.Close()
				t.Fatal("unsafe database accepted")
			}
			after, err := os.ReadFile(file)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("rejected database was replaced", err)
			}
		})
	}
}

func TestCrashWriter(t *testing.T) {
	if os.Getenv("UNION_TEST_CRASH_WRITER") != "1" {
		return
	}
	s, err := Open(context.Background(), os.Getenv("UNION_TEST_STATE_DIR"))
	if err != nil {
		t.Fatal(err)
	}
	op, err := s.Accept(context.Background(), "req-durable", 0, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Advance(context.Background(), op.ID, 0, state.Running, "before-external-action", ""); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("UPDATE resources SET generation=2 WHERE id='vault'"); err != nil {
		t.Fatal(err)
	}
	fmt.Println("READY")
	for {
		time.Sleep(time.Hour)
	}
}

func TestSIGKILLPreservesCommittedStateAndRollsBackUncommitted(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCrashWriter$")
	cmd.Env = append(os.Environ(), "UNION_TEST_CRASH_WRITER=1", "UNION_TEST_STATE_DIR="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	ready := make(chan bool, 1)
	go func() { scanner := bufio.NewScanner(stdout); ready <- scanner.Scan() && scanner.Text() == "READY" }()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("helper did not commit state")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("helper timeout")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	s := openStore(t, dir)
	r, err := s.Resource(context.Background(), vaultRef)
	if err != nil || r.Generation != 1 {
		t.Fatalf("crash recovery lost committed state: %+v %v", r, err)
	}
	pending, err := s.Pending(context.Background())
	if err != nil || len(pending) != 1 || pending[0].Status != state.Running || pending[0].Step != "before-external-action" {
		t.Fatalf("interrupted operation lost: %+v %v", pending, err)
	}
	retry, err := s.Accept(context.Background(), "req-durable", 0, resourceDocument(t))
	if err != nil || retry.ID != pending[0].ID {
		t.Fatal("request idempotency lost after crash", err)
	}
}
