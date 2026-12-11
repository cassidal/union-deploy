package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

var ErrNotApplied = errors.New("operation requires an idle, applied Nepod")

type LocalBackup struct {
	StopRequested bool           `json:"stopRequested"`
	StagingState  string         `json:"stagingState,omitempty"`
	StagingReason string         `json:"stagingReason,omitempty"`
	Deliveries    []DeliveryView `json:"deliveries,omitempty"`
	StagingReady  bool           `json:"stagingReady"`
	Directory     string         `json:"directory,omitempty"`
	Events        []BackupEvent  `json:"events,omitempty"`
	StopConfirmed bool           `json:"stopConfirmed"`
	Phase         string         `json:"phase"`
	ContainerID   string         `json:"containerID,omitempty"`
	ErrorCode     string         `json:"errorCode,omitempty"`
	CapturedAt    *time.Time     `json:"dataCapturedAt,omitempty"`
	UpdatedAt     time.Time      `json:"updatedAt"`
}

type BackupEvent struct {
	Phase      string    `json:"phase"`
	ErrorCode  string    `json:"errorCode,omitempty"`
	RecordedAt time.Time `json:"recordedAt"`
}

func readBackup(ctx context.Context, q queryRower, id string) (LocalBackup, error) {
	var b LocalBackup
	var captured, updated int64
	err := q.QueryRowContext(ctx, "SELECT phase,container_id,stop_confirmed,error_code,captured_at,updated_at,stop_requested FROM local_backups WHERE operation_id=?", id).Scan(&b.Phase, &b.ContainerID, &b.StopConfirmed, &b.ErrorCode, &captured, &updated, &b.StopRequested)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if captured != 0 {
		t := time.Unix(0, captured).UTC()
		b.CapturedAt = &t
	}
	b.UpdatedAt = time.Unix(0, updated).UTC()
	b.StagingReady = b.Phase == "ready"
	if b.StagingReady {
		b.Directory = "staging/" + id + ".ready"
	}
	return b, err
}
func (s *Store) LocalBackup(ctx context.Context, id string) (LocalBackup, error) {
	b, err := readBackup(ctx, s.db, id)
	if err == nil {
		err = readStagingState(ctx, s.db, id, &b)
	}
	return b, err
}

// AcceptBackup shares the global request namespace and retries before checking
// current state, so a lost response can safely be retried after later applies.
func (s *Store) AcceptBackup(ctx context.Context, requestID, id string, generation uint64) (state.Operation, error) {
	return s.acceptLocal(ctx, requestID, id, generation, "backup", "")
}

func (s *Store) acceptLocal(ctx context.Context, requestID, id string, generation uint64, kind, source string, remoteSource ...RemoteRestoreSource) (state.Operation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return state.Operation{}, err
	}
	defer tx.Rollback()
	op, err := s.acceptLocalTx(ctx, tx, time.Now().UTC(), requestID, id, generation, kind, source, remoteSource...)
	if err != nil {
		return state.Operation{}, err
	}
	return op, tx.Commit()
}
func (s *Store) acceptLocalTx(ctx context.Context, tx *sql.Tx, now time.Time, requestID, id string, generation uint64, kind, source string, remoteSource ...RemoteRestoreSource) (state.Operation, error) {
	var empty state.Operation
	if spec.ValidateID(requestID) != nil || spec.ValidateID(id) != nil || generation == 0 || generation >= math.MaxInt64 {
		return empty, ErrGenerationConflict
	}
	fingerprint := fmt.Sprintf("backup.run:%s:%d", id, generation)
	if kind == "restore" {
		fingerprint = fmt.Sprintf("restore.verify:%s:%d:%s", id, generation, source)
	}
	var remote *RemoteRestoreSource
	if len(remoteSource) == 1 {
		remote = &remoteSource[0]
		fingerprint = fmt.Sprintf("restore.remote:%s:%d:%s:%d:%s", id, generation, remote.DestinationID, remote.Generation, remote.SnapshotID)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(fingerprint)))
	var old, opID string
	err := tx.QueryRowContext(ctx, "SELECT fingerprint,operation_id FROM requests WHERE id=?", requestID).Scan(&old, &opID)
	if err == nil {
		if old != hash {
			return empty, ErrIdempotencyConflict
		}
		return readOperation(ctx, tx, opID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	if kind == "backup" {
		var pending int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM operations WHERE type='backup' AND status IN ('queued','running')").Scan(&pending); err != nil {
			return empty, err
		}
		if pending >= MaxPendingBackups {
			return empty, ErrCapacity
		}
		if err = deliveryCapacity(ctx, tx, 64); err != nil {
			return empty, err
		}
	}
	if kind == "restore" && remote == nil {
		if err = stagingAvailable(ctx, tx, source); err != nil {
			return empty, err
		}
	}
	var current, applied uint64
	var busy int
	err = tx.QueryRowContext(ctx, "SELECT generation,applied_generation FROM resources WHERE kind='Nepod' AND id=?", id).Scan(&current, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, ErrNotFound
	}
	if err != nil {
		return empty, err
	}
	if current != generation {
		return empty, ErrGenerationConflict
	}
	if current != applied {
		return empty, ErrNotApplied
	}
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM resource_maintenance WHERE kind='Nepod' AND resource_id=?)+(SELECT count(*) FROM operations WHERE kind='Nepod' AND resource_id=? AND status IN ('queued','running'))`, id, id).Scan(&busy)
	if err != nil {
		return empty, err
	}
	if busy != 0 {
		return empty, ErrNotApplied
	}
	if remote != nil {
		if err = checkDestination(ctx, tx, remote.DestinationID, remote.Generation, true); err != nil {
			return empty, err
		}
	}
	if kind == "restore" && remote == nil {
		var ready int
		err = tx.QueryRowContext(ctx, `SELECT count(*) FROM local_backups b JOIN operations o ON o.id=b.operation_id WHERE o.id=? AND o.resource_id=? AND o.kind='Nepod' AND o.status='completed' AND b.phase='ready'`, source, id).Scan(&ready)
		if err != nil {
			return empty, err
		}
		if ready != 1 {
			return empty, ErrBackupNotReady
		}
	}
	var token [16]byte
	if _, err = rand.Read(token[:]); err != nil {
		return empty, err
	}
	opID = "op-" + hex.EncodeToString(token[:])
	_, err = tx.ExecContext(ctx, `INSERT INTO operations(id,request_id,kind,resource_id,generation,type,status,created_at,updated_at) VALUES(?,?,'Nepod',?,?,?,'queued',?,?)`, opID, requestID, id, generation, kind, now.UnixNano(), now.UnixNano())
	if err != nil {
		return empty, err
	}
	localSQL := "INSERT INTO local_backups(operation_id,phase,updated_at) VALUES(?,'pending',?)"
	localArgs := []any{opID, now.UnixNano()}
	if kind == "restore" {
		localSQL = "INSERT INTO local_restores(operation_id,backup_operation_id,phase,updated_at) VALUES(?,?,'pending',?)"
		localArgs = []any{opID, source, now.UnixNano()}
		if remote != nil {
			localSQL = "INSERT INTO local_restores(operation_id,destination_id,destination_generation,snapshot_id,phase,updated_at) VALUES(?,?,?,?,'pending',?)"
			localArgs = []any{opID, remote.DestinationID, remote.Generation, remote.SnapshotID, now.UnixNano()}
		}
	}
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO requests VALUES(?,?,?)", []any{requestID, hash, opID}},
		{"INSERT INTO operation_execution(operation_id) VALUES(?)", []any{opID}},
		{localSQL, localArgs},
	} {
		if _, err = tx.ExecContext(ctx, statement.sql, statement.args...); err != nil {
			return empty, err
		}
	}
	op, err := readOperation(ctx, tx, opID)
	if err != nil {
		return empty, err
	}
	return op, nil
}

// SetBackup records a phase before external effects and only under maintenance.
// Final phases are immutable. An interrupted copying phase is never reentered.
func (s *Store) SetBackup(ctx context.Context, id, phase, containerID, code string, captured *time.Time) error {
	return s.setBackup(ctx, id, phase, containerID, code, captured, false)
}
func (s *Store) BeginBackupAssets(ctx context.Context, id, containerID string) error {
	return s.setBackup(ctx, id, "copying", containerID, "", nil, true)
}
func (s *Store) setBackup(ctx context.Context, id, phase, containerID, code string, captured *time.Time, assets bool) error {
	if code != "" && !errorCodePattern.MatchString(code) {
		return ErrOperationConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, err := readBackup(ctx, tx, id)
	if err != nil {
		return err
	}
	allowed := old.Phase == "pending" && (phase == "copying" || phase == "failed") || old.Phase == "copying" && (phase == "recovering" || phase == "ready") || old.Phase == "recovering" && (phase == "recovering" || phase == "failed")
	if !allowed {
		return ErrOperationConflict
	}
	var held int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM resource_maintenance WHERE operation_id=?", id).Scan(&held); err != nil {
		return err
	}
	if held != 1 {
		return ErrOperationConflict
	}
	ts := int64(0)
	if captured != nil {
		ts = captured.UnixNano()
	}
	now := time.Now().UTC().UnixNano()
	if _, err = tx.ExecContext(ctx, "UPDATE local_backups SET phase=?,container_id=?,error_code=?,captured_at=?,updated_at=?,stop_requested=CASE WHEN ? THEN 0 ELSE stop_requested END WHERE operation_id=?", phase, containerID, code, ts, now, assets, id); err != nil {
		return err
	}
	if old.Phase != phase || old.ErrorCode != code {
		if _, err = tx.ExecContext(ctx, "INSERT INTO backup_events(operation_id,phase,error_code,recorded_at) VALUES(?,?,?,?)", id, phase, code, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ConfirmBackupStopped is durable proof that the stop request finished, so
// recovery must not race a timed-out stop by starting a still-running container.
func (s *Store) ConfirmBackupStopped(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE local_backups SET stop_confirmed=1 WHERE operation_id=? AND phase IN ('copying','recovering') AND EXISTS(SELECT 1 FROM resource_maintenance WHERE operation_id=?)`, id, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrOperationConflict
	}
	return err
}

func (s *Store) RequestBackupStop(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE local_backups SET stop_requested=1 WHERE operation_id=? AND phase='copying' AND EXISTS(SELECT 1 FROM resource_maintenance WHERE operation_id=?)`, id, id)
	return changed(result, err)
}
