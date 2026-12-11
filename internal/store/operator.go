package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"uniondeploy/internal/state"
)

// OperationSummary omits the unbounded journal and all resource documents.
type OperationSummary struct {
	state.Operation
	Execution  state.Execution `json:"execution"`
	NextAction string          `json:"nextAction,omitempty"`
}

func (s *Store) operationSummary(ctx context.Context, op state.Operation) (*OperationSummary, error) {
	e, err := s.Execution(ctx, op.ID)
	if err != nil {
		return nil, err
	}
	code := op.ErrorCode
	if code == "" {
		code = e.ErrorCode
	}
	if code == "" && (e.Phase == "blocked" || e.Phase == "waiting_driver") {
		code = e.Phase
	}
	return &OperationSummary{Operation: op, Execution: e, NextAction: state.NextAction(code)}, nil
}

func (s *Store) LatestOperation(ctx context.Context, ref state.ResourceRef) (*OperationSummary, error) {
	op, err := scanOperation(s.db.QueryRowContext(ctx, "SELECT "+operationColumns+" FROM operations WHERE kind=? AND resource_id=? ORDER BY rowid DESC LIMIT 1", ref.Kind, ref.ID))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.operationSummary(ctx, op)
}

// ActiveOperations is independently bounded; resource pagination never hides
// active work on another resource. A targeted request restricts this list.
func (s *Store) ActiveOperations(ctx context.Context, ref *state.ResourceRef) ([]OperationSummary, bool, error) {
	query := "SELECT " + operationColumns + " FROM operations WHERE status IN ('queued','running')"
	var args []any
	if ref != nil {
		query += " AND kind=? AND resource_id=?"
		args = append(args, ref.Kind, ref.ID)
	}
	query += " ORDER BY CASE status WHEN 'running' THEN 0 ELSE 1 END,created_at,id LIMIT 51"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	ops := []state.Operation{}
	for rows.Next() {
		op, e := scanOperation(rows)
		if e != nil {
			rows.Close()
			return nil, false, e
		}
		ops = append(ops, op)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, false, err
	}
	more := len(ops) > 50
	if more {
		ops = ops[:50]
	}
	out := make([]OperationSummary, 0, len(ops))
	for _, op := range ops {
		v, e := s.operationSummary(ctx, op)
		if e != nil {
			return nil, false, e
		}
		out = append(out, *v)
	}
	return out, more, nil
}

type RestoreCheck struct {
	OperationID           string                `json:"operationID"`
	Generation            uint64                `json:"generation"`
	Status                state.OperationStatus `json:"status"`
	Phase                 string                `json:"phase"`
	BackupOperationID     string                `json:"backupOperationID,omitempty"`
	DestinationID         string                `json:"destinationID,omitempty"`
	DestinationGeneration uint64                `json:"destinationGeneration,omitempty"`
	SnapshotID            string                `json:"snapshotID,omitempty"`
	UpdatedAt             time.Time             `json:"updatedAt"`
	ErrorCode             string                `json:"errorCode,omitempty"`
	// This is the agent's integrity/SQLite/isolated-health probe, not a user login test.
	VerificationScope string `json:"verificationScope"`
}

func (s *Store) LatestRestoreCheck(ctx context.Context, id string, verifiedOnly bool) (*RestoreCheck, error) {
	query := `SELECT o.id,o.generation,o.status,r.phase,coalesce(r.backup_operation_id,''),r.destination_id,r.destination_generation,r.snapshot_id,r.updated_at,coalesce(nullif(r.error_code,''),o.error_code) FROM local_restores r JOIN operations o ON o.id=r.operation_id WHERE o.kind='Nepod' AND o.resource_id=?`
	if verifiedOnly {
		query += " AND o.status='completed' AND r.phase='verified'"
	}
	query += " ORDER BY o.rowid DESC LIMIT 1"
	var v RestoreCheck
	var at int64
	err := s.db.QueryRowContext(ctx, query, id).Scan(&v.OperationID, &v.Generation, &v.Status, &v.Phase, &v.BackupOperationID, &v.DestinationID, &v.DestinationGeneration, &v.SnapshotID, &at, &v.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.UpdatedAt = time.Unix(0, at).UTC()
	v.VerificationScope = "integrity_sqlite_isolated_health"
	return &v, nil
}
