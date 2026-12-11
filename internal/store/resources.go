package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

var (
	ErrGenerationConflict  = errors.New("resource generation conflict")
	ErrIdempotencyConflict = errors.New("request identifier was already used for different content")
	ErrNotFound            = errors.New("resource or operation not found")
	ErrOperationConflict   = errors.New("operation revision or transition conflict")
	ErrReferenceNotFound   = errors.New("required secret or backup destination is missing or unavailable")
)

// Accept persists desired state, its immutable revision, request identity,
// operation and desired schedule atomically. Admission checks for secret and
// destination existence belong to the API layer (stage 3), not this low-level
// persistence method. Nothing is deployed or executed by Accept.
func (s *Store) Accept(ctx context.Context, requestID string, expected uint64, document []byte) (state.Operation, error) {
	return s.accept(ctx, requestID, expected, document, nil)
}

// Admit checks references inside the acceptance transaction, after retry lookup.
// Secret availability is checked at admission time; the executor must recheck
// it before use because an administrator can replace files outside SQLite.
func (s *Store) Admit(ctx context.Context, requestID string, expected uint64, document []byte, secrets func(context.Context, []string) error) (state.Operation, error) {
	if secrets == nil {
		return state.Operation{}, ErrReferenceNotFound
	}
	return s.accept(ctx, requestID, expected, document, func(ctx context.Context, tx *sql.Tx, resource spec.Resource) error {
		refs := spec.CollectReferences(resource)
		if err := secrets(ctx, refs.Secrets); err != nil {
			return ErrReferenceNotFound
		}
		for _, id := range refs.Destinations {
			var found int
			err := tx.QueryRowContext(ctx, "SELECT 1 FROM resources WHERE kind=? AND id=?", spec.KindBackupDestination, id).Scan(&found)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrReferenceNotFound
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) accept(ctx context.Context, requestID string, expected uint64, document []byte, admission func(context.Context, *sql.Tx, spec.Resource) error) (state.Operation, error) {
	var empty state.Operation
	if err := spec.ValidateID(requestID); err != nil {
		return empty, err
	}
	if expected >= math.MaxInt64 {
		return empty, ErrGenerationConflict
	}
	r, err := spec.DecodeJSON(document)
	if err != nil {
		return empty, err
	}
	canonical, err := json.Marshal(r)
	if err != nil {
		return empty, err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(append([]byte(fmt.Sprintf("apply:%d:", expected)), canonical...)))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	var previousHash, previousID string
	err = tx.QueryRowContext(ctx, "SELECT fingerprint, operation_id FROM requests WHERE id=?", requestID).Scan(&previousHash, &previousID)
	if err == nil {
		if previousHash != fingerprint {
			return empty, ErrIdempotencyConflict
		}
		// Retry lookup intentionally precedes current-generation checks.
		return readOperation(ctx, tx, previousID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	var current uint64
	err = tx.QueryRowContext(ctx, "SELECT generation FROM resources WHERE kind=? AND id=?", r.ResourceKind(), r.ResourceID()).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	if current != expected {
		return empty, ErrGenerationConflict
	}
	if n, ok := r.(*spec.Nepod); ok && current > 0 {
		var previous string
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(document, '$.spec.initialBackup'), '') FROM resource_generations WHERE kind=? AND id=? AND generation=?", r.ResourceKind(), r.ResourceID(), current).Scan(&previous); err != nil {
			return empty, err
		}
		if n.Spec.InitialBackup != previous {
			return empty, ErrGenerationConflict
		}
	}
	if admission != nil {
		if err := admission(ctx, tx, r); err != nil {
			return empty, err
		}
	}
	now := time.Now().UTC()
	generation := current + 1
	if current == 0 {
		_, err = tx.ExecContext(ctx, "INSERT INTO resources(kind,id,generation,created_at,updated_at) VALUES(?,?,?,?,?)", r.ResourceKind(), r.ResourceID(), generation, now.UnixNano(), now.UnixNano())
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE resources SET generation=?,updated_at=? WHERE kind=? AND id=?", generation, now.UnixNano(), r.ResourceKind(), r.ResourceID())
	}
	if err != nil {
		return empty, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO resource_generations VALUES(?,?,?,?,?)", r.ResourceKind(), r.ResourceID(), generation, canonical, now.UnixNano()); err != nil {
		return empty, err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return empty, err
	}
	op := state.Operation{ID: "op-" + hex.EncodeToString(token[:]), RequestID: requestID, Resource: state.ResourceRef{Kind: r.ResourceKind(), ID: r.ResourceID()}, Generation: generation, Type: "apply", Status: state.Queued, CreatedAt: now, UpdatedAt: now}
	if _, err := tx.ExecContext(ctx, `INSERT INTO operations(id,request_id,kind,resource_id,generation,type,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, op.ID, requestID, op.Resource.Kind, op.Resource.ID, generation, op.Type, op.Status, now.UnixNano(), now.UnixNano()); err != nil {
		return empty, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO requests VALUES(?,?,?)", requestID, fingerprint, op.ID); err != nil {
		return empty, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO operation_execution(operation_id) VALUES(?)", op.ID); err != nil {
		return empty, err
	}
	if nepod, ok := r.(*spec.Nepod); ok {
		if err := saveDesiredSchedule(ctx, tx, nepod, generation, now); err != nil {
			return empty, err
		}
	}
	if err := tx.Commit(); err != nil {
		return empty, err
	}
	return op, nil
}

func saveDesiredSchedule(ctx context.Context, tx *sql.Tx, nepod *spec.Nepod, generation uint64, now time.Time) error {
	if nepod.Spec.Backup == nil {
		_, err := tx.ExecContext(ctx, "DELETE FROM schedules WHERE kind=? AND resource_id=?", spec.KindNepod, nepod.Metadata.ID)
		return err
	}
	every, err := time.ParseDuration(nepod.Spec.Backup.Every)
	if err != nil {
		return err
	}
	next := now.Add(every).UnixNano()
	_, err = tx.ExecContext(ctx, `INSERT INTO schedules(kind,resource_id,generation,every_ns,next_run_at,enabled) VALUES(?,?,?,?,?,?)
        ON CONFLICT(kind,resource_id) DO UPDATE SET
        generation=excluded.generation,
        next_run_at=CASE WHEN schedules.every_ns=excluded.every_ns THEN schedules.next_run_at ELSE excluded.next_run_at END,
        every_ns=excluded.every_ns, enabled=excluded.enabled`, spec.KindNepod, nepod.Metadata.ID, generation, int64(every), next, nepod.Spec.State == spec.StateRunning)
	return err
}

func (s *Store) Resource(ctx context.Context, ref state.ResourceRef) (state.Resource, error) {
	result := state.Resource{Ref: ref}
	err := s.db.QueryRowContext(ctx, `SELECT r.generation,r.applied_generation,g.document FROM resources r JOIN resource_generations g
        ON r.kind=g.kind AND r.id=g.id AND r.generation=g.generation WHERE r.kind=? AND r.id=?`, ref.Kind, ref.ID).Scan(&result.Generation, &result.AppliedGeneration, &result.Document)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return result, err
}

// Generation returns the original immutable input for a queued/running operation,
// even when a newer desired configuration has already been accepted.
func (s *Store) Generation(ctx context.Context, ref state.ResourceRef, generation uint64) (json.RawMessage, error) {
	if generation > math.MaxInt64 {
		return nil, ErrNotFound
	}
	var document []byte
	err := s.db.QueryRowContext(ctx, "SELECT document FROM resource_generations WHERE kind=? AND id=? AND generation=?", ref.Kind, ref.ID, generation).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return document, err
}

func (s *Store) Schedule(ctx context.Context, ref state.ResourceRef) (state.Schedule, error) {
	result := state.Schedule{Resource: ref}
	var every, next int64
	err := s.db.QueryRowContext(ctx, "SELECT generation,every_ns,next_run_at,enabled FROM schedules WHERE kind=? AND resource_id=?", ref.Kind, ref.ID).Scan(&result.Generation, &every, &next, &result.Enabled)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	result.Every = time.Duration(every)
	result.NextRunAt = time.Unix(0, next).UTC()
	return result, err
}
