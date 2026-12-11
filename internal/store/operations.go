package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"regexp"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

const operationColumns = "id,request_id,kind,resource_id,generation,revision,type,status,step,error_code,created_at,updated_at"

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type scanner interface{ Scan(...any) error }

func scanOperation(row scanner) (state.Operation, error) {
	var op state.Operation
	var created, updated int64
	err := row.Scan(&op.ID, &op.RequestID, &op.Resource.Kind, &op.Resource.ID, &op.Generation, &op.Revision, &op.Type, &op.Status, &op.Step, &op.ErrorCode, &created, &updated)
	op.CreatedAt = time.Unix(0, created).UTC()
	op.UpdatedAt = time.Unix(0, updated).UTC()
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return op, err
}

func readOperation(ctx context.Context, q queryRower, id string) (state.Operation, error) {
	return scanOperation(q.QueryRowContext(ctx, "SELECT "+operationColumns+" FROM operations WHERE id=?", id))
}

func (s *Store) Operation(ctx context.Context, id string) (state.Operation, error) {
	return readOperation(ctx, s.db, id)
}

// Pending preserves running status after restart. Only the executor can
// reconcile an interrupted external action; startup never declares it completed.
func (s *Store) Pending(ctx context.Context) ([]state.Operation, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+operationColumns+" FROM operations WHERE status IN ('queued','running') ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]state.Operation, 0)
	for rows.Next() {
		op, err := scanOperation(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, op)
	}
	return result, rows.Err()
}

var errorCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Advance appends a durable step and updates operation state using a revision
// precondition. It records intent/outcome; it does not perform external effects.
func (s *Store) Advance(ctx context.Context, id string, revision uint64, status state.OperationStatus, step, errorCode string) (state.Operation, error) {
	var empty state.Operation
	if spec.ValidateID(step) != nil || revision >= math.MaxInt64 || (errorCode != "" && !errorCodePattern.MatchString(errorCode)) {
		return empty, ErrOperationConflict
	}
	if (status == state.Failed || status == state.Partial) != (errorCode != "") {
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
	if op.Revision != revision || !transitionAllowed(op.Status, status) {
		return empty, ErrOperationConflict
	}
	// Executor checkpoints and their maintenance lock must only be changed by
	// the atomic execution transitions, never by the low-level journal API.
	var owned int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM resource_maintenance WHERE kind=? AND resource_id=?", op.Resource.Kind, op.Resource.ID).Scan(&owned); err != nil {
		return empty, err
	}
	if owned != 0 {
		return empty, ErrOperationConflict
	}
	if status == state.Running {
		var applied uint64
		if err := tx.QueryRowContext(ctx, "SELECT applied_generation FROM resources WHERE kind=? AND id=?", op.Resource.Kind, op.Resource.ID).Scan(&applied); err != nil {
			return empty, err
		}
		if op.Generation < applied {
			return empty, ErrOperationConflict
		}
		var other int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM operations WHERE kind=? AND resource_id=? AND status='running' AND id<>?", op.Resource.Kind, op.Resource.ID, id).Scan(&other); err != nil {
			return empty, err
		}
		if other != 0 {
			return empty, ErrOperationConflict
		}
	}
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, "INSERT INTO operation_steps(operation_id,sequence,name,status,error_code,recorded_at) VALUES(?,?,?,?,?,?)", id, revision+1, step, status, errorCode, now.UnixNano()); err != nil {
		return empty, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE operations SET revision=?,status=?,step=?,error_code=?,updated_at=? WHERE id=?", revision+1, status, step, errorCode, now.UnixNano(), id); err != nil {
		return empty, err
	}
	if status == state.Completed && op.Type == "apply" {
		if _, err := tx.ExecContext(ctx, "UPDATE resources SET applied_generation=max(applied_generation,?) WHERE kind=? AND id=?", op.Generation, op.Resource.Kind, op.Resource.ID); err != nil {
			return empty, err
		}
	}
	if err := tx.Commit(); err != nil {
		return empty, err
	}
	op.Revision, op.Status, op.Step, op.ErrorCode, op.UpdatedAt = revision+1, status, step, errorCode, now
	return op, nil
}

func transitionAllowed(from, to state.OperationStatus) bool {
	switch from {
	case state.Queued:
		return to == state.Running || to == state.Failed || to == state.Superseded
	case state.Running:
		return to == state.Running || to == state.Completed || to == state.Partial || to == state.Failed
	}
	return false
}

func (s *Store) Steps(ctx context.Context, id string) ([]state.OperationStep, error) {
	if _, err := s.Operation(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT sequence,name,status,error_code,recorded_at,phase,step_index,attempt FROM operation_steps WHERE operation_id=? ORDER BY sequence", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]state.OperationStep, 0)
	for rows.Next() {
		var step state.OperationStep
		var recorded int64
		if err := rows.Scan(&step.Sequence, &step.Name, &step.Status, &step.ErrorCode, &recorded, &step.Phase, &step.StepIndex, &step.Attempt); err != nil {
			return nil, err
		}
		step.RecordedAt = time.Unix(0, recorded).UTC()
		result = append(result, step)
	}
	return result, rows.Err()
}
