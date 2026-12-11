package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type StagingStatus struct {
	Bytes      int64     `json:"bytes"`
	Copies     int       `json:"copies"`
	FreeBytes  int64     `json:"freeBytes"`
	MaxBytes   int64     `json:"maxBytes"`
	MaxCopies  int       `json:"maxCopies"`
	ErrorCode  string    `json:"errorCode,omitempty"`
	ObservedAt time.Time `json:"observedAt"`
}

func (s *Store) ObserveStaging(ctx context.Context, v StagingStatus) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO staging_observation VALUES(1,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET bytes=excluded.bytes,copies=excluded.copies,free_bytes=excluded.free_bytes,max_bytes=excluded.max_bytes,max_copies=excluded.max_copies,error_code=excluded.error_code,observed_at=excluded.observed_at`, v.Bytes, v.Copies, v.FreeBytes, v.MaxBytes, v.MaxCopies, v.ErrorCode, v.ObservedAt.UnixNano())
	return err
}
func (s *Store) StagingStatus(ctx context.Context) (*StagingStatus, error) {
	var v StagingStatus
	var at int64
	err := s.db.QueryRowContext(ctx, "SELECT bytes,copies,free_bytes,max_bytes,max_copies,error_code,observed_at FROM staging_observation WHERE id=1").Scan(&v.Bytes, &v.Copies, &v.FreeBytes, &v.MaxBytes, &v.MaxCopies, &v.ErrorCode, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.ObservedAt = time.Unix(0, at).UTC()
	return &v, nil
}

// ClaimStagingGC reserves a fully delivered, unpinned source before touching
// the filesystem. Admissions check the same marker in their transaction.
func (s *Store) ClaimStagingGC(ctx context.Context) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id string
	// Resume an interrupted deletion first, without re-evaluating availability.
	err = tx.QueryRowContext(ctx, "SELECT operation_id FROM staging_gc WHERE state='deleting' ORDER BY updated_at LIMIT 1").Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err = tx.QueryRowContext(ctx, `SELECT b.operation_id FROM local_backups b JOIN operations o ON o.id=b.operation_id
 WHERE b.phase='ready' AND o.status='completed' AND NOT EXISTS(SELECT 1 FROM staging_gc g WHERE g.operation_id=b.operation_id)
 AND EXISTS(SELECT 1 FROM backup_deliveries d WHERE d.backup_operation_id=b.operation_id)
 AND NOT EXISTS(SELECT 1 FROM backup_deliveries d JOIN operations dest ON dest.id=d.operation_id
 WHERE d.backup_operation_id=b.operation_id AND NOT EXISTS(
 SELECT 1 FROM backup_deliveries ok JOIN operations success ON success.id=ok.operation_id WHERE ok.backup_operation_id=b.operation_id
 AND success.resource_id=dest.resource_id AND success.generation=dest.generation AND success.status='completed' AND ok.phase='completed'))
 AND NOT EXISTS(SELECT 1 FROM backup_deliveries d JOIN operations active ON active.id=d.operation_id WHERE d.backup_operation_id=b.operation_id AND active.status IN ('queued','running'))
 AND NOT EXISTS(SELECT 1 FROM local_restores r JOIN operations active ON active.id=r.operation_id WHERE r.backup_operation_id=b.operation_id AND active.status IN ('queued','running'))
 AND NOT EXISTS(SELECT 1 FROM delivery_jobs j JOIN backup_deliveries d ON d.operation_id=j.root_id WHERE d.backup_operation_id=b.operation_id AND j.state IN ('active','waiting'))
 ORDER BY o.rowid LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO staging_gc VALUES(?,'deleting','delivered_capacity',?)", id, time.Now().UnixNano()); err != nil {
		return "", err
	}
	return id, tx.Commit()
}
func (s *Store) PendingStagingGC(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, "SELECT operation_id FROM staging_gc WHERE state='deleting' ORDER BY updated_at LIMIT 1").Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
func (s *Store) FinishStagingGC(ctx context.Context, id string) error {
	r, err := s.db.ExecContext(ctx, "UPDATE staging_gc SET state='deleted',updated_at=? WHERE operation_id=? AND state='deleting'", time.Now().UnixNano(), id)
	return changed(r, err)
}
func readStagingState(ctx context.Context, q queryRower, id string, b *LocalBackup) error {
	var state, reason string
	err := q.QueryRowContext(ctx, "SELECT state,reason FROM staging_gc WHERE operation_id=?", id).Scan(&state, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	b.StagingReady = false
	b.Directory = ""
	b.StagingState = state
	b.StagingReason = reason
	return nil
}
