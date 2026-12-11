package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"uniondeploy/internal/state"
)

func scheduledFixture(t *testing.T, s *Store) time.Time {
	t.Helper()
	ctx := context.Background()
	op, err := s.Accept(ctx, "scheduled-apply", 0, resourceDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	schedule, err := s.Schedule(ctx, vaultRef)
	if err != nil {
		t.Fatal(err)
	}
	return schedule.NextRunAt
}
func countBackups(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM operations WHERE type='backup'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func failBackupFixture(t *testing.T, s *Store, id string) {
	t.Helper()
	ctx := context.Background()
	op, err := s.Operation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	op, err = s.Move(ctx, id, op.Revision, Claim, strings.Repeat("a", 64), "claim", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetBackup(ctx, id, "failed", "", "test_failure", nil); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Move(ctx, id, op.Revision, Fail, "", "failed", "test_failure", time.Time{}); err != nil {
		t.Fatal(err)
	}
}
func TestSchedulerCoalescesAtomicallyAcrossRestartAndClockChanges(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := openStore(t, root)
	due := scheduledFixture(t, s)
	now := due.Add(24 * time.Hour)
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- s.AutomationTick(ctx, now) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if countBackups(t, s) != 1 {
		t.Fatal("missed slots caused a burst")
	}
	status, _ := s.ScheduleStatus(ctx, "vault")
	first := status.LastOperationID
	if !status.NextRunAt.Equal(now.Add(30 * time.Minute)) {
		t.Fatal(status)
	}
	s.Close()
	s = openStore(t, root)
	if err := s.AutomationTick(ctx, now); err != nil {
		t.Fatal(err)
	}
	if countBackups(t, s) != 1 {
		t.Fatal("restart duplicated slot")
	}
	failBackupFixture(t, s, first)
	// Returning to an already used wall-clock range still gets a new sequence.
	back := due.Add(-time.Hour)
	if err := s.AutomationTick(ctx, back); err != nil {
		t.Fatal(err)
	}
	status, _ = s.ScheduleStatus(ctx, "vault")
	if status.NextRunAt.After(back.Add(30 * time.Minute)) {
		t.Fatal("backwards clock froze schedule")
	}
	if err := s.AutomationTick(ctx, *status.NextRunAt); err != nil {
		t.Fatal(err)
	}
	status, _ = s.ScheduleStatus(ctx, "vault")
	if status.LastOperationID == first || countBackups(t, s) != 2 {
		t.Fatal("clock rollback replayed old request")
	}
}
func TestSchedulerRollsBackSlotAndOperationTogether(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	due := scheduledFixture(t, s)
	if _, err := s.db.Exec("CREATE TRIGGER reject_slot BEFORE UPDATE OF last_run_at ON schedules BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if err := s.AutomationTick(ctx, due); err == nil {
		t.Fatal("expected write failure")
	}
	if countBackups(t, s) != 0 {
		t.Fatal("orphan scheduled operation")
	}
	s.db.Exec("DROP TRIGGER reject_slot")
	if err := s.AutomationTick(ctx, due); err != nil {
		t.Fatal(err)
	}
	if countBackups(t, s) != 1 {
		t.Fatal("slot lost")
	}
}
func TestSchedulerSkipsBusyUnappliedDisabledAndStagingPressure(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	due := scheduledFixture(t, s)
	manual, err := s.AcceptBackup(ctx, "manual", "vault", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AutomationTick(ctx, due); err != nil {
		t.Fatal(err)
	}
	v, _ := s.ScheduleStatus(ctx, "vault")
	if v.ErrorCode != "schedule_busy_or_unapplied" || countBackups(t, s) != 1 {
		t.Fatal(v)
	}
	failBackupFixture(t, s, manual.ID)
	s.ObserveStaging(ctx, StagingStatus{ErrorCode: "staging_limit", ObservedAt: due})
	if err = s.AutomationTick(ctx, *v.NextRunAt); err != nil {
		t.Fatal(err)
	}
	v, _ = s.ScheduleStatus(ctx, "vault")
	if v.ErrorCode != "schedule_capacity" || countBackups(t, s) != 1 {
		t.Fatal(v)
	}
	s.ObserveStaging(ctx, StagingStatus{ObservedAt: due})
	raw := strings.Replace(string(resourceDocument(t)), `"state":"running"`, `"state":"suspended"`, 1)
	if _, err = s.Accept(ctx, "suspend", 1, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	if err = s.AutomationTick(ctx, due.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if countBackups(t, s) != 1 {
		t.Fatal("disabled schedule ran")
	}
	if _, err = s.Accept(ctx, "resume", 2, resourceDocument(t)); err != nil {
		t.Fatal(err)
	}
	if err = s.AutomationTick(ctx, due.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if countBackups(t, s) != 1 {
		t.Fatal("unapplied generation ran")
	}
}
func deliveryFixture(t *testing.T, s *Store) (state.Operation, state.Operation) {
	t.Helper()
	ctx := context.Background()
	b := readyBackupFixture(t, s)
	d, err := s.Accept(ctx, "destination", 0, destinationDocument("backup-b"))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, d)
	op, err := s.AcceptDelivery(ctx, "delivery", "backup-b", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	return b, op
}
func settleDelivery(t *testing.T, s *Store, op state.Operation, code string) {
	t.Helper()
	ctx := context.Background()
	var err error
	op, err = s.Move(ctx, op.ID, op.Revision, Claim, strings.Repeat("a", 64), "claim", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	phase, snapshot := "failed", ""
	if code == "" {
		phase = "completed"
		snapshot = strings.Repeat("b", 64)
	}
	if err = s.SetDelivery(ctx, op.ID, phase, snapshot, code); err != nil {
		t.Fatal(err)
	}
	if code != "" {
		_, err = s.Move(ctx, op.ID, op.Revision, Fail, "", "failed", code, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, action := range []ExecutionAction{Intent, StepDone, Finish} {
		op, err = s.Move(ctx, op.ID, op.Revision, action, strings.Repeat("a", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
}
func TestDeliveryRetryBudgetSurvivesRestartAndExhausts(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := openStore(t, root)
	_, op := deliveryFixture(t, s)
	rootID := op.ID
	now := time.Now().UTC()
	for attempt := 1; attempt <= 5; attempt++ {
		settleDelivery(t, s, op, "remote_repository_unavailable")
		if err := s.AutomationTick(ctx, now); err != nil {
			t.Fatal(err)
		}
		job, err := s.DeliveryRetry(ctx, rootID)
		if err != nil || job.Attempts != attempt {
			t.Fatal(job, err)
		}
		if attempt == 5 {
			if job.State != "exhausted" || job.NextAt != nil {
				t.Fatal(job)
			}
			break
		}
		if job.State != "waiting" || job.NextAt == nil {
			t.Fatal(job)
		}
		if err = s.AutomationTick(ctx, job.NextAt.Add(-time.Nanosecond)); err != nil {
			t.Fatal(err)
		}
		s.Close()
		s = openStore(t, root)
		now = *job.NextAt
		if err = s.AutomationTick(ctx, now); err != nil {
			t.Fatal(err)
		}
		job, _ = s.DeliveryRetry(ctx, rootID)
		if job.Attempts != attempt+1 || job.State != "active" {
			t.Fatal(job)
		}
		op, err = s.Operation(ctx, job.LatestID)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.AutomationTick(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	s.db.QueryRow("SELECT count(*) FROM backup_deliveries").Scan(&n)
	if n != 5 {
		t.Fatal(n)
	}
	if err := s.AutomationTick(ctx, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.db.QueryRow("SELECT count(*) FROM backup_deliveries").Scan(&n)
	if n != 5 {
		t.Fatal("budget reset", n)
	}
}
func TestPermanentDeliveryFailureDoesNotRetry(t *testing.T) {
	s := openStore(t, t.TempDir())
	_, op := deliveryFixture(t, s)
	settleDelivery(t, s, op, "remote_backup_invalid")
	if err := s.AutomationTick(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	j, _ := s.DeliveryRetry(context.Background(), op.ID)
	if j.State != "stopped" {
		t.Fatal(j)
	}
}
func TestGCOnlyFullyDeliveredAndNotPinned(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	b, d := deliveryFixture(t, s)
	if id, err := s.ClaimStagingGC(ctx); err != nil || id != "" {
		t.Fatal("undelivered copy selected", id, err)
	}
	settleDelivery(t, s, d, "")
	s.AutomationTick(ctx, time.Now())
	restore, err := s.AcceptRestore(ctx, "restore-pin", "vault", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := s.ClaimStagingGC(ctx); err != nil || id != "" {
		t.Fatal("pinned copy selected", id, err)
	}
	claimed, err := s.Move(ctx, restore.ID, 0, Claim, strings.Repeat("a", 64), "claim", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Move(ctx, restore.ID, claimed.Revision, Fail, "", "failed", "test_failure", time.Time{}); err != nil {
		t.Fatal(err)
	}
	id, err := s.ClaimStagingGC(ctx)
	if err != nil || id != b.ID {
		t.Fatal(id, err)
	}
	if _, err = s.AcceptRestore(ctx, "restore-late", "vault", 1, b.ID); !errors.Is(err, ErrBackupNotReady) {
		t.Fatal("GC raced restore", err)
	}
	if _, err = s.AcceptDelivery(ctx, "deliver-late", "backup-b", 1, b.ID); !errors.Is(err, ErrBackupNotReady) {
		t.Fatal("GC raced delivery", err)
	}
	view, err := s.OperationView(ctx, b.ID)
	if err != nil || view.Backup.StagingReady || view.Backup.StagingState != "deleting" {
		t.Fatal(view, err)
	}
	if err = s.FinishStagingGC(ctx, id); err != nil {
		t.Fatal(err)
	}
}
func TestMigrationV7EnrollsDeliveryWithoutLosingHistory(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.Exec("PRAGMA foreign_keys=ON")
	if err = migrate(ctx, db, migrations()[:7]); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	b := readyBackupFixture(t, s)
	raw := destinationDocument("backup-b")
	d, err := s.Accept(ctx, "destination", 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, d)
	if _, err = db.Exec("INSERT INTO operations(id,request_id,kind,resource_id,generation,type,status,created_at,updated_at) VALUES('op-old','old','BackupDestination','backup-b',1,'deliver','failed',1,1)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO backup_deliveries(operation_id,backup_operation_id,phase,error_code) VALUES('op-old',?,'failed','remote_timeout')", b.ID); err != nil {
		t.Fatal(err)
	}
	if err = migrate(ctx, db, migrations()); err != nil {
		t.Fatal(err)
	}
	if err = s.AutomationTick(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	job, err := s.DeliveryRetry(ctx, "op-old")
	if err != nil || job.Attempts != 1 || job.State != "waiting" {
		t.Fatal(job, err)
	}
}
func TestProtectionUsesCaptureTimeAndRejectsFutureClock(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	b, d := deliveryFixture(t, s)
	settleDelivery(t, s, d, "")
	var doc map[string]any
	json.Unmarshal(resourceDocument(t), &doc)
	doc["spec"].(map[string]any)["backup"].(map[string]any)["destinations"] = []string{"backup-b"}
	raw, _ := json.Marshal(doc)
	op, err := s.Accept(ctx, "policy", 1, raw)
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	captured := time.Now().Add(-2 * time.Hour)
	s.db.Exec("UPDATE local_backups SET captured_at=? WHERE operation_id=?", captured.UnixNano(), b.ID)
	v, err := s.Protection(ctx, vaultRef, time.Now())
	if err != nil || len(v) != 1 || v[0].Fresh || v[0].ErrorCode != "backup_stale" {
		t.Fatal(v, err)
	}
	v, err = s.Protection(ctx, vaultRef, captured.Add(-time.Hour))
	if err != nil || v[0].ErrorCode != "clock_skew" {
		t.Fatal(v, err)
	}
}

func queueBackupFixture(t *testing.T, s *Store, id string) state.Operation {
	t.Helper()
	ctx := context.Background()
	var doc map[string]any
	json.Unmarshal(resourceDocument(t), &doc)
	doc["metadata"].(map[string]any)["id"] = id
	delete(doc["spec"].(map[string]any), "backup")
	raw, _ := json.Marshal(doc)
	op, err := s.Accept(ctx, "apply-"+id, 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	op, err = s.AcceptBackup(ctx, "backup-"+id, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func TestPendingBackupBudgetAndRetryAdmission(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	var first state.Operation
	for i := 0; i < MaxPendingBackups; i++ {
		op := queueBackupFixture(t, s, fmt.Sprintf("vault-%d", i))
		if i == 0 {
			first = op
		}
	}
	retry, err := s.AcceptBackup(ctx, first.RequestID, first.Resource.ID, 1)
	if err != nil || retry.ID != first.ID {
		t.Fatal("retry blocked by capacity", err)
	}
	// Capacity rejection has no side effects, even if the target itself is busy.
	if _, err = s.AcceptBackup(ctx, "over-capacity", first.Resource.ID, 1); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRow("SELECT count(*) FROM requests WHERE id='over-capacity'").Scan(&n)
	if n != 0 {
		t.Fatal("capacity failure wrote request")
	}
}
func TestOnlyOneLocalBackupMayClaimAcrossNepods(t *testing.T) {
	s := openStore(t, t.TempDir())
	ctx := context.Background()
	a := queueBackupFixture(t, s, "vault-a")
	b := queueBackupFixture(t, s, "vault-b")
	var err error
	a, err = s.Move(ctx, a.ID, 0, Claim, strings.Repeat("a", 64), "claim", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Move(ctx, b.ID, 0, Claim, strings.Repeat("a", 64), "claim", "", time.Time{}); !errors.Is(err, ErrOperationConflict) {
		t.Fatal("two copy slots claimed", err)
	}
	runnable, err := s.Runnable(ctx, time.Now(), 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range runnable {
		if op.ID == b.ID {
			t.Fatal("copy busy loop")
		}
	}
	if _, err = s.Move(ctx, a.ID, a.Revision, Fail, "", "failed", "test_failure", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Move(ctx, b.ID, 0, Claim, strings.Repeat("a", 64), "claim", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
}
func TestRetryClockRebaseAndDestinationChange(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	_, op := deliveryFixture(t, s)
	settleDelivery(t, s, op, "remote_timeout")
	now := time.Now()
	if err := s.AutomationTick(ctx, now); err != nil {
		t.Fatal(err)
	}
	back := now.Add(-24 * time.Hour)
	if err := s.AutomationTick(ctx, back); err != nil {
		t.Fatal(err)
	}
	job, _ := s.DeliveryRetry(ctx, op.ID)
	if job.NextAt.After(back.Add(30 * time.Minute)) {
		t.Fatal("retry frozen", job)
	}
	changed, err := s.Accept(ctx, "change-destination", 1, destinationDocument("backup-b"))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, changed)
	if err = s.AutomationTick(ctx, *job.NextAt); err != nil {
		t.Fatal(err)
	}
	job, _ = s.DeliveryRetry(ctx, op.ID)
	if job.State != "stopped" || job.ErrorCode != "destination_changed" || job.Attempts != 1 {
		t.Fatal(job)
	}
}

func TestBusyDestinationCannotStarveOtherRetryJobs(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	b, first := deliveryFixture(t, s)
	settleDelivery(t, s, first, "remote_timeout")
	c, err := s.Accept(ctx, "dest-c", 0, destinationDocument("backup-c"))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, c)
	// A migrated backlog can be larger than a single scheduler batch. B has a
	// live operation; the due C job must not wait for 200 B jobs to expire.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 201; i++ {
		op, err := insertDelivery(ctx, tx, fmt.Sprintf("old-b-%d", i), "backup-b", 1, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		tx.ExecContext(ctx, "UPDATE operations SET status='failed' WHERE id=?", op.ID)
		tx.ExecContext(ctx, "UPDATE backup_deliveries SET phase='failed',error_code='remote_timeout' WHERE operation_id=?", op.ID)
		tx.ExecContext(ctx, "UPDATE delivery_jobs SET state='waiting',next_at=1 WHERE root_id=?", op.ID)
	}
	live, err := insertDelivery(ctx, tx, "live-b", "backup-b", 1, b.ID)
	if err != nil || live.ID == "" {
		t.Fatal(err)
	}
	waiting, err := insertDelivery(ctx, tx, "waiting-c", "backup-c", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx.ExecContext(ctx, "UPDATE operations SET status='failed' WHERE id=?", waiting.ID)
	tx.ExecContext(ctx, "UPDATE backup_deliveries SET phase='failed',error_code='remote_timeout' WHERE operation_id=?", waiting.ID)
	tx.ExecContext(ctx, "UPDATE delivery_jobs SET state='waiting',next_at=2 WHERE root_id=?", waiting.ID)
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = s.AutomationTick(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	job, err := s.DeliveryRetry(ctx, waiting.ID)
	if err != nil || job.Attempts != 2 || job.State != "active" {
		t.Fatal("C starved by B", job, err)
	}
}
