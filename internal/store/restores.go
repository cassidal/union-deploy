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

var ErrBackupNotReady = errors.New("completed local backup for this Nepod required")

type LocalRestore struct {
	DestinationID         string        `json:"destinationID,omitempty"`
	DestinationGeneration uint64        `json:"destinationGeneration,omitempty"`
	SnapshotID            string        `json:"snapshotID,omitempty"`
	BackupOperationID     string        `json:"backupOperationID,omitempty"`
	Phase                 string        `json:"phase"`
	ContainerID           string        `json:"containerID,omitempty"`
	Directory             string        `json:"directory,omitempty"`
	ErrorCode             string        `json:"errorCode,omitempty"`
	UpdatedAt             time.Time     `json:"updatedAt"`
	Events                []BackupEvent `json:"events,omitempty"`
}

func readRestore(ctx context.Context, q queryRower, id string) (LocalRestore, error) {
	var r LocalRestore
	var ts int64
	err := q.QueryRowContext(ctx, "SELECT coalesce(backup_operation_id,''),destination_id,destination_generation,snapshot_id,phase,container_id,error_code,updated_at FROM local_restores WHERE operation_id=?", id).Scan(&r.BackupOperationID, &r.DestinationID, &r.DestinationGeneration, &r.SnapshotID, &r.Phase, &r.ContainerID, &r.ErrorCode, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	r.UpdatedAt = time.Unix(0, ts).UTC()
	if r.Phase == "verified" {
		r.Directory = "restores/" + id
	}
	return r, err
}
func (s *Store) LocalRestore(ctx context.Context, id string) (LocalRestore, error) {
	return readRestore(ctx, s.db, id)
}
func (s *Store) AcceptRestore(ctx context.Context, requestID, id string, generation uint64, source string) (state.Operation, error) {
	if spec.ValidateID(source) != nil {
		return state.Operation{}, ErrBackupNotReady
	}
	return s.acceptLocal(ctx, requestID, id, generation, "restore", source)
}
func (s *Store) SetRestore(ctx context.Context, id, phase, containerID, code string) error {
	if code != "" && !errorCodePattern.MatchString(code) {
		return ErrOperationConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, err := readRestore(ctx, tx, id)
	if err != nil {
		return err
	}
	allowed := old.Phase == "pending" && (phase == "copying" || phase == "failed") || old.Phase == "copying" && (phase == "checking" || phase == "recovering") || old.Phase == "checking" && (phase == "verified" || phase == "recovering") || old.Phase == "recovering" && (phase == "recovering" || phase == "failed")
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
	ts := time.Now().UTC().UnixNano()
	if _, err = tx.ExecContext(ctx, "UPDATE local_restores SET phase=?,container_id=?,error_code=?,updated_at=? WHERE operation_id=?", phase, containerID, code, ts, id); err != nil {
		return err
	}
	if old.Phase != phase || old.ErrorCode != code {
		if _, err = tx.ExecContext(ctx, "INSERT INTO restore_events(operation_id,phase,error_code,recorded_at) VALUES(?,?,?,?)", id, phase, code, ts); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type RemoteRestoreSource struct {
	DestinationID string
	Generation    uint64
	SnapshotID    string
}

func (s *Store) AcceptRemoteRestore(ctx context.Context, requestID, id string, generation uint64, source RemoteRestoreSource) (state.Operation, error) {
	if spec.ValidateID(source.DestinationID) != nil || source.Generation == 0 || source.Generation >= math.MaxInt64 || !spec.ValidSHA256(source.SnapshotID) {
		return state.Operation{}, ErrReferenceNotFound
	}
	return s.acceptLocal(ctx, requestID, id, generation, "restore", "", source)
}
