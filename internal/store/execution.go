package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

func readExecution(ctx context.Context, q queryRower, id string) (state.Execution, error) {
	var e state.Execution
	var next int64
	err := q.QueryRowContext(ctx, `SELECT plan_id,step_index,phase,attempts,checks,next_attempt_at,error_code FROM operation_execution WHERE operation_id=?`, id).Scan(&e.PlanID, &e.StepIndex, &e.Phase, &e.Attempts, &e.Checks, &next, &e.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	if next != 0 {
		t := time.Unix(0, next).UTC()
		e.NextAttemptAt = &t
	}
	return e, err
}

func (s *Store) Execution(ctx context.Context, id string) (state.Execution, error) {
	return readExecution(ctx, s.db, id)
}

func (s *Store) Maintenance(ctx context.Context, ref state.ResourceRef) (*state.Maintenance, error) {
	var m state.Maintenance
	err := s.db.QueryRowContext(ctx, "SELECT operation_id,generation,reason FROM resource_maintenance WHERE kind=? AND resource_id=?", ref.Kind, ref.ID).Scan(&m.OperationID, &m.Generation, &m.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &m, err
}

// PrepareRecovery is a startup barrier. Legacy/inconsistent running entries
// are fenced off; known plans keep their checkpoint and are always probed first.
// It must run before workers or any future reconciler starts.
func (s *Store) PrepareRecovery(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO resource_maintenance(kind,resource_id,operation_id,generation,reason)
 SELECT kind,resource_id,id,generation,'recovery' FROM operations WHERE status='running'
 AND NOT EXISTS(SELECT 1 FROM resource_maintenance m WHERE m.kind=operations.kind AND m.resource_id=operations.resource_id)`)
	if err != nil {
		return err
	}
	// Low-level pre-executor Advance calls may have no usable plan, including on v3.
	_, err = tx.ExecContext(ctx, `UPDATE operation_execution SET phase='blocked',error_code='legacy_recovery_required',next_attempt_at=0
 WHERE plan_id='' AND operation_id IN(SELECT id FROM operations WHERE status='running')`)
	if err != nil {
		return err
	}
	var invalid int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM operations o WHERE o.status='running' AND
 (NOT EXISTS(SELECT 1 FROM operation_execution e WHERE e.operation_id=o.id) OR
 NOT EXISTS(SELECT 1 FROM resource_maintenance m WHERE m.operation_id=o.id AND m.kind=o.kind AND m.resource_id=o.resource_id AND m.generation=o.generation))`).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid != 0 {
		return ErrOperationConflict
	}
	return tx.Commit()
}

// Runnable is bounded; running recovery takes precedence, while maintenance
// prevents a new generation from overtaking unfinished effects on that resource.
func (s *Store) Runnable(ctx context.Context, now time.Time, limit int) ([]state.Operation, error) {
	if limit < 1 || limit > 200 {
		return nil, ErrOperationConflict
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+operationColumns+` FROM operations WHERE id IN (
 SELECT o.id FROM operations o JOIN operation_execution e ON e.operation_id=o.id
 WHERE e.phase NOT IN ('blocked','done') AND e.next_attempt_at<=? AND
 (o.status='running' OR (o.status='queued' AND (o.type<>'backup' OR NOT EXISTS(SELECT 1 FROM operations b WHERE b.type='backup' AND b.status='running')) AND NOT EXISTS(
 SELECT 1 FROM resource_maintenance m WHERE m.kind=o.kind AND m.resource_id=o.resource_id)))
 ) ORDER BY CASE status WHEN 'running' THEN 0 ELSE 1 END,updated_at,id LIMIT ?`, now.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []state.Operation{}
	for rows.Next() {
		op, err := scanOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

type ExecutionAction string

const (
	WaitDriver ExecutionAction = "waiting-driver"
	Claim      ExecutionAction = "claim"
	Intent     ExecutionAction = "intent"
	Effect     ExecutionAction = "effect"
	Retry      ExecutionAction = "retry"
	StepDone   ExecutionAction = "step-done"
	Block      ExecutionAction = "block"
	Finish     ExecutionAction = "finish"
	Fail       ExecutionAction = "fail"
	Supersede  ExecutionAction = "supersede"
)

// Move commits a checkpoint, journal event, operation revision and maintenance
// changes together. Only this method may advance executor-owned operations.
func (s *Store) Move(ctx context.Context, id string, revision uint64, action ExecutionAction, planID, step, code string, next time.Time) (state.Operation, error) {
	var empty state.Operation
	if revision >= math.MaxInt64 || spec.ValidateID(step) != nil || (code != "" && !errorCodePattern.MatchString(code)) {
		return empty, ErrOperationConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	op, err := readOperation(ctx, tx, id)
	if err != nil {
		return empty, err
	}
	if op.Revision != revision || (op.Status != state.Queued && op.Status != state.Running) {
		return empty, ErrOperationConflict
	}
	e, err := readExecution(ctx, tx, id)
	if err != nil {
		return empty, err
	}
	status := op.Status
	eventIndex, eventAttempt := e.StepIndex, e.Attempts
	if op.Status == state.Running {
		var owner string
		if err := tx.QueryRowContext(ctx, "SELECT operation_id FROM resource_maintenance WHERE kind=? AND resource_id=?", op.Resource.Kind, op.Resource.ID).Scan(&owner); err != nil {
			return empty, err
		}
		if owner != id {
			return empty, ErrOperationConflict
		}
	}
	switch action {
	case WaitDriver:
		if status != state.Queued || code == "" {
			return empty, ErrOperationConflict
		}
		e.Phase = "waiting_driver"
	case Supersede, Claim:
		if status != state.Queued {
			return empty, ErrOperationConflict
		}
		var current uint64
		var held int
		if err := tx.QueryRowContext(ctx, "SELECT generation FROM resources WHERE kind=? AND id=?", op.Resource.Kind, op.Resource.ID).Scan(&current); err != nil {
			return empty, err
		}
		if action == Supersede {
			if op.Generation >= current {
				return empty, ErrOperationConflict
			}
			status = state.Superseded
			e.Phase = "done"
			if op.Type == "backup" {
				if _, err := tx.ExecContext(ctx, "UPDATE local_backups SET phase='failed',error_code='backup_superseded',updated_at=? WHERE operation_id=? AND phase='pending'", time.Now().UnixNano(), id); err != nil {
					return empty, err
				}
			}
			if op.Type == "deliver" {
				if _, err := tx.ExecContext(ctx, "UPDATE backup_deliveries SET phase='failed',error_code='delivery_superseded' WHERE operation_id=?", id); err != nil {
					return empty, err
				}
			}
			if op.Type == "restore" {
				if _, err := tx.ExecContext(ctx, "UPDATE local_restores SET phase='failed',error_code='restore_superseded',updated_at=? WHERE operation_id=? AND phase='pending'", time.Now().UnixNano(), id); err != nil {
					return empty, err
				}
			}
		} else {
			if op.Type == "backup" {
				var active int
				if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM operations WHERE type='backup' AND status='running'").Scan(&active); err != nil {
					return empty, err
				}
				if active != 0 {
					return empty, ErrOperationConflict
				}
			}
			if current != op.Generation || len(planID) != 64 {
				return empty, ErrOperationConflict
			}
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM resource_maintenance WHERE kind=? AND resource_id=?", op.Resource.Kind, op.Resource.ID).Scan(&held); err != nil {
				return empty, err
			}
			if held != 0 {
				return empty, ErrOperationConflict
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO resource_maintenance VALUES(?,?,?,?,?)", op.Resource.Kind, op.Resource.ID, id, op.Generation, op.Type); err != nil {
				return empty, err
			}
			e.PlanID = planID
			e.Phase = "ready"
			status = state.Running
		}
	case Intent:
		if status != state.Running || e.Phase != "ready" {
			return empty, ErrOperationConflict
		}
		e.Phase = "intent"
	case Effect:
		if status != state.Running || !probePhase(e.Phase) {
			return empty, ErrOperationConflict
		}
		e.Phase = "verify"
		e.Attempts++
		eventAttempt = e.Attempts
	case Retry:
		if status != state.Running || !probePhase(e.Phase) || code == "" || next.IsZero() {
			return empty, ErrOperationConflict
		}
		e.Phase = "retry"
		e.Checks++
	case StepDone:
		if status != state.Running || !probePhase(e.Phase) {
			return empty, ErrOperationConflict
		}
		e.StepIndex++
		e.Attempts = 0
		e.Checks = 0
		e.Phase = "ready"
	case Block:
		if status != state.Running || code == "" {
			return empty, ErrOperationConflict
		}
		e.Phase = "blocked"
	case Fail:
		if status != state.Running || code == "" {
			return empty, ErrOperationConflict
		}
		status = state.Failed
		e.Phase = "done"
		if _, err := tx.ExecContext(ctx, "DELETE FROM resource_maintenance WHERE operation_id=?", id); err != nil {
			return empty, err
		}
	case Finish:
		if status != state.Running || e.Phase != "ready" {
			return empty, ErrOperationConflict
		}
		if op.Type == "backup" {
			if err := enqueuePolicyDeliveries(ctx, tx, op); err != nil {
				return empty, err
			}
		}
		status = state.Completed
		e.Phase = "done"
		if op.Type == "apply" {
			if _, err := tx.ExecContext(ctx, "UPDATE resources SET applied_generation=max(applied_generation,?) WHERE kind=? AND id=?", op.Generation, op.Resource.Kind, op.Resource.ID); err != nil {
				return empty, err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM resource_maintenance WHERE operation_id=?", id); err != nil {
			return empty, err
		}
	default:
		return empty, ErrOperationConflict
	}
	now := time.Now().UTC()
	nextNS := int64(0)
	if !next.IsZero() {
		nextNS = next.UnixNano()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE operation_execution SET plan_id=?,step_index=?,phase=?,attempts=?,checks=?,next_attempt_at=?,error_code=? WHERE operation_id=?`, e.PlanID, e.StepIndex, e.Phase, e.Attempts, e.Checks, nextNS, code, id); err != nil {
		return empty, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO operation_steps VALUES(?,?,?,?,?,?,?,?,?)`, id, revision+1, step, status, code, now.UnixNano(), string(action), eventIndex, eventAttempt); err != nil {
		return empty, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE operations SET revision=?,status=?,step=?,error_code=?,updated_at=? WHERE id=?", revision+1, status, step, code, now.UnixNano(), id); err != nil {
		return empty, err
	}
	if err := tx.Commit(); err != nil {
		return empty, err
	}
	op.Revision++
	op.Status = status
	op.Step = step
	op.ErrorCode = code
	op.UpdatedAt = now
	return op, nil
}

func probePhase(phase string) bool { return phase == "intent" || phase == "verify" || phase == "retry" }

// DeferUnavailable prevents repeated journal entries while a driver is absent.
func (s *Store) DeferUnavailable(ctx context.Context, id string, revision uint64, next time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE operation_execution SET next_attempt_at=? WHERE operation_id=? AND phase='waiting_driver'
 AND EXISTS(SELECT 1 FROM operations WHERE id=? AND revision=? AND status='queued')`, next.UnixNano(), id, id, revision)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrOperationConflict
	}
	return err
}

type OperationView struct {
	state.Operation
	DeliveryRetry  *DeliveryRetry        `json:"deliveryRetry,omitempty"`
	Delivery       *DeliveryView         `json:"delivery,omitempty"`
	Restore        *LocalRestore         `json:"restore,omitempty"`
	Backup         *LocalBackup          `json:"backup,omitempty"`
	Execution      *state.Execution      `json:"execution,omitempty"`
	Steps          []state.OperationStep `json:"steps"`
	StepsTruncated bool                  `json:"stepsTruncated"`
}

// OperationView returns one consistent snapshot and the latest 200 journal
// entries. The full append-only journal remains in SQLite.
func (s *Store) OperationView(ctx context.Context, id string) (OperationView, error) {
	var view OperationView
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return view, err
	}
	defer tx.Rollback()
	view.Operation, err = readOperation(ctx, tx, id)
	if err != nil {
		return view, err
	}
	if view.Type == "deliver" {
		d, err := readDelivery(ctx, tx, id)
		if err != nil {
			return view, err
		}
		view.Delivery = &d
		if view.DeliveryRetry, err = readDeliveryRetry(ctx, tx, id); err != nil {
			return view, err
		}
	}
	if view.Type == "restore" {
		r, err := readRestore(ctx, tx, id)
		if err != nil {
			return view, err
		}
		view.Restore = &r
		rows, err := tx.QueryContext(ctx, "SELECT phase,error_code,recorded_at FROM restore_events WHERE operation_id=? ORDER BY sequence DESC LIMIT 32", id)
		if err != nil {
			return view, err
		}
		for rows.Next() {
			var e BackupEvent
			var ts int64
			if err = rows.Scan(&e.Phase, &e.ErrorCode, &ts); err != nil {
				rows.Close()
				return view, err
			}
			e.RecordedAt = time.Unix(0, ts).UTC()
			r.Events = append(r.Events, e)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return view, err
		}
		for i, j := 0, len(r.Events)-1; i < j; i, j = i+1, j-1 {
			r.Events[i], r.Events[j] = r.Events[j], r.Events[i]
		}
	}
	if view.Type == "backup" {
		b, err := readBackup(ctx, tx, id)
		if err != nil {
			return view, err
		}
		if err = readStagingState(ctx, tx, id, &b); err != nil {
			return view, err
		}
		view.Backup = &b
		rows, err := tx.QueryContext(ctx, "SELECT "+deliveryColumns+" FROM backup_deliveries d JOIN operations o ON o.id=d.operation_id WHERE d.backup_operation_id=? ORDER BY o.created_at,o.id", id)
		if err != nil {
			return view, err
		}
		for rows.Next() {
			d, e := scanDelivery(rows)
			if e != nil {
				rows.Close()
				return view, e
			}
			b.Deliveries = append(b.Deliveries, d)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return view, err
		}
		rows, err = tx.QueryContext(ctx, "SELECT phase,error_code,recorded_at FROM backup_events WHERE operation_id=? ORDER BY sequence DESC LIMIT 32", id)
		if err != nil {
			return view, err
		}
		for rows.Next() {
			var event BackupEvent
			var ts int64
			if err = rows.Scan(&event.Phase, &event.ErrorCode, &ts); err != nil {
				rows.Close()
				return view, err
			}
			event.RecordedAt = time.Unix(0, ts).UTC()
			view.Backup.Events = append(view.Backup.Events, event)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return view, err
		}
		for i, j := 0, len(view.Backup.Events)-1; i < j; i, j = i+1, j-1 {
			view.Backup.Events[i], view.Backup.Events[j] = view.Backup.Events[j], view.Backup.Events[i]
		}
	}
	e, err := readExecution(ctx, tx, id)
	if err == nil {
		view.Execution = &e
	} else if !errors.Is(err, ErrNotFound) {
		return view, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT sequence,name,status,error_code,recorded_at,phase,step_index,attempt FROM operation_steps WHERE operation_id=? ORDER BY sequence DESC LIMIT 201`, id)
	if err != nil {
		return view, err
	}
	view.Steps = []state.OperationStep{}
	for rows.Next() {
		var st state.OperationStep
		var timestamp int64
		if err := rows.Scan(&st.Sequence, &st.Name, &st.Status, &st.ErrorCode, &timestamp, &st.Phase, &st.StepIndex, &st.Attempt); err != nil {
			rows.Close()
			return view, err
		}
		st.RecordedAt = time.Unix(0, timestamp).UTC()
		view.Steps = append(view.Steps, st)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return view, err
	}
	if len(view.Steps) > 200 {
		view.Steps = view.Steps[:200]
		view.StepsTruncated = true
	}
	for i, j := 0, len(view.Steps)-1; i < j; i, j = i+1, j-1 {
		view.Steps[i], view.Steps[j] = view.Steps[j], view.Steps[i]
	}
	return view, tx.Commit()
}
