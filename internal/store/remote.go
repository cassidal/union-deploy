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

type RemoteResult struct {
	Phase     string `json:"phase"`
	ErrorCode string `json:"errorCode,omitempty"`
}

func (s *Store) RemoteResult(ctx context.Context, id string) (RemoteResult, error) {
	var v RemoteResult
	err := s.db.QueryRowContext(ctx, "SELECT phase,error_code FROM remote_results WHERE operation_id=?", id).Scan(&v.Phase, &v.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return v, err
}
func (s *Store) SetRemoteResult(ctx context.Context, id, phase, code string) error {
	if (phase != "running" && phase != "completed" && phase != "failed") || code != "" && !errorCodePattern.MatchString(code) {
		return ErrOperationConflict
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO remote_results SELECT ?,?,? WHERE EXISTS(SELECT 1 FROM resource_maintenance WHERE operation_id=?)
 ON CONFLICT(operation_id) DO UPDATE SET phase=excluded.phase,error_code=excluded.error_code WHERE remote_results.phase='running'`, id, phase, code, id)
	return changed(res, err)
}
func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrOperationConflict
	}
	return err
}
func (s *Store) DestinationRepository(ctx context.Context, id string, g uint64) (string, error) {
	var hash string
	err := s.db.QueryRowContext(ctx, "SELECT repository_id FROM destination_repositories WHERE destination_id=? AND generation=?", id, g).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return hash, err
}
func (s *Store) RecordDestination(ctx context.Context, id string, g uint64, hash string) error {
	if !spec.ValidSHA256(hash) {
		return ErrOperationConflict
	}
	// Identity is immutable for a generation. A lost/replaced remote repository
	// must never be silently reinitialized on a previously applied destination.
	result, err := s.db.ExecContext(ctx, `INSERT INTO destination_repositories VALUES(?,?,?) ON CONFLICT(destination_id,generation) DO UPDATE SET repository_id=excluded.repository_id WHERE repository_id=excluded.repository_id`, id, g, hash)
	return changed(result, err)
}
func (s *Store) RepositoryData(ctx context.Context, id string) (DataDirectory, error) {
	var d DataDirectory
	d.ID = id
	err := s.db.QueryRowContext(ctx, "SELECT ready,device,inode FROM repository_data WHERE repository_id=?", id).Scan(&d.Ready, &d.Device, &d.Inode)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return d, err
}
func (s *Store) ReserveRepository(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO repository_data(repository_id) VALUES(?) ON CONFLICT DO NOTHING", id)
	return err
}
func (s *Store) MarkRepositoryReady(ctx context.Context, id string, device, inode uint64) error {
	result, err := s.db.ExecContext(ctx, "UPDATE repository_data SET ready=1,device=?,inode=? WHERE repository_id=? AND ready=0", device, inode, id)
	return changed(result, err)
}

type DeliveryView struct {
	OperationID           string                `json:"operationID"`
	BackupOperationID     string                `json:"backupOperationID"`
	DestinationID         string                `json:"destinationID"`
	DestinationGeneration uint64                `json:"destinationGeneration"`
	Phase                 string                `json:"phase"`
	Status                state.OperationStatus `json:"status"`
	SnapshotID            string                `json:"snapshotID,omitempty"`
	ErrorCode             string                `json:"errorCode,omitempty"`
	DeliveredAt           *time.Time            `json:"deliveredAt,omitempty"`
}

const deliveryColumns = "d.operation_id,d.backup_operation_id,o.resource_id,o.generation,d.phase,o.status,d.snapshot_id,d.error_code,d.delivered_at"

func scanDelivery(row interface{ Scan(...any) error }) (DeliveryView, error) {
	var d DeliveryView
	var ts int64
	err := row.Scan(&d.OperationID, &d.BackupOperationID, &d.DestinationID, &d.DestinationGeneration, &d.Phase, &d.Status, &d.SnapshotID, &d.ErrorCode, &ts)
	if ts != 0 {
		v := time.Unix(0, ts).UTC()
		d.DeliveredAt = &v
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return d, err
}
func readDelivery(ctx context.Context, q queryRower, id string) (DeliveryView, error) {
	return scanDelivery(q.QueryRowContext(ctx, "SELECT "+deliveryColumns+" FROM backup_deliveries d JOIN operations o ON o.id=d.operation_id WHERE d.operation_id=?", id))
}
func (s *Store) Delivery(ctx context.Context, id string) (DeliveryView, error) {
	return readDelivery(ctx, s.db, id)
}
func (s *Store) SetDelivery(ctx context.Context, id, phase, snapshot, code string) error {
	if (phase != "uploading" && phase != "completed" && phase != "failed") || (snapshot != "" && !spec.ValidSHA256(snapshot)) || (phase == "completed" && snapshot == "") || code != "" && !errorCodePattern.MatchString(code) {
		return ErrOperationConflict
	}
	ts := int64(0)
	if phase == "completed" {
		ts = time.Now().UTC().UnixNano()
	}
	result, err := s.db.ExecContext(ctx, `UPDATE backup_deliveries SET phase=?,snapshot_id=?,error_code=?,delivered_at=? WHERE operation_id=? AND phase IN ('pending','uploading') AND EXISTS(SELECT 1 FROM resource_maintenance WHERE operation_id=?)`, phase, snapshot, code, ts, id, id)
	return changed(result, err)
}
func newOperationID() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return "op-" + hex.EncodeToString(token[:]), nil
}
func insertDelivery(ctx context.Context, tx *sql.Tx, requestID, destination string, g uint64, backup string) (state.Operation, error) {
	return insertDeliveryAttempt(ctx, tx, requestID, destination, g, backup, "", 1)
}
func insertDeliveryAttempt(ctx context.Context, tx *sql.Tx, requestID, destination string, g uint64, backup, root string, attempt int) (state.Operation, error) {
	id, err := newOperationID()
	if err != nil {
		return state.Operation{}, err
	}
	now := time.Now().UTC().UnixNano()
	if _, err = tx.ExecContext(ctx, `INSERT INTO operations(id,request_id,kind,resource_id,generation,type,status,created_at,updated_at) VALUES(?,?,'BackupDestination',?,?,'deliver','queued',?,?)`, id, requestID, destination, g, now, now); err != nil {
		return state.Operation{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO operation_execution(operation_id) VALUES(?)", id); err != nil {
		return state.Operation{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO backup_deliveries(operation_id,backup_operation_id) VALUES(?,?)", id, backup); err != nil {
		return state.Operation{}, err
	}
	if root == "" {
		root = id
		if _, err = tx.ExecContext(ctx, "INSERT INTO delivery_jobs(root_id,latest_id,attempts) VALUES(?,?,1)", id, id); err != nil {
			return state.Operation{}, err
		}
	} else {
		if _, err = tx.ExecContext(ctx, "UPDATE delivery_jobs SET latest_id=?,attempts=?,state='active',next_at=0 WHERE root_id=?", id, attempt, root); err != nil {
			return state.Operation{}, err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO delivery_attempts VALUES(?,?,?)", id, root, attempt); err != nil {
		return state.Operation{}, err
	}
	return readOperation(ctx, tx, id)
}
func (s *Store) AcceptDelivery(ctx context.Context, requestID, id string, g uint64, source string) (state.Operation, error) {
	var empty state.Operation
	if spec.ValidateID(requestID) != nil || spec.ValidateID(id) != nil || spec.ValidateID(source) != nil || g == 0 || g >= math.MaxInt64 {
		return empty, ErrGenerationConflict
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("backup.deliver:%s:%d:%s", id, g, source))))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	var previous, operation string
	err = tx.QueryRowContext(ctx, "SELECT fingerprint,operation_id FROM requests WHERE id=?", requestID).Scan(&previous, &operation)
	if err == nil {
		if previous != fingerprint {
			return empty, ErrIdempotencyConflict
		}
		return readOperation(ctx, tx, operation)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	if err = checkDestination(ctx, tx, id, g, true); err != nil {
		return empty, err
	}
	if err = stagingAvailable(ctx, tx, source); err != nil {
		return empty, err
	}
	var pending int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM operations WHERE type='deliver' AND status IN ('queued','running')").Scan(&pending); err != nil {
		return empty, err
	}
	if pending >= MaxPendingDeliveries {
		return empty, ErrCapacity
	}
	if err = deliveryCapacity(ctx, tx, 1); err != nil {
		return empty, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM delivery_jobs j JOIN backup_deliveries b ON b.operation_id=j.root_id JOIN operations o ON o.id=b.operation_id JOIN operations latest ON latest.id=j.latest_id WHERE b.backup_operation_id=? AND o.resource_id=? AND o.generation=? AND (j.state='waiting' OR (j.state='active' AND latest.status IN ('queued','running')))`, source, id, g).Scan(&pending); err != nil {
		return empty, err
	}
	if pending != 0 {
		return empty, ErrNotApplied
	}
	var ready int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM local_backups b JOIN operations o ON o.id=b.operation_id WHERE o.id=? AND o.status='completed' AND b.phase='ready'`, source).Scan(&ready); err != nil {
		return empty, err
	}
	if ready != 1 {
		return empty, ErrBackupNotReady
	}
	op, err := insertDelivery(ctx, tx, requestID, id, g, source)
	if err != nil {
		return empty, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO requests VALUES(?,?,?)", requestID, fingerprint, op.ID); err != nil {
		return empty, err
	}
	return op, tx.Commit()
}
func checkDestination(ctx context.Context, q queryRower, id string, g uint64, applied bool) error {
	var current, ready uint64
	err := q.QueryRowContext(ctx, "SELECT generation,applied_generation FROM resources WHERE kind='BackupDestination' AND id=?", id).Scan(&current, &ready)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReferenceNotFound
	}
	if err != nil {
		return err
	}
	if current != g {
		return ErrGenerationConflict
	}
	if applied && ready != g {
		return ErrNotApplied
	}
	return nil
}

// Called in the same transaction that completes the local backup. Each target
// gets its own queue entry/lock, so a failed B does not cancel C or the backup.
func enqueuePolicyDeliveries(ctx context.Context, tx *sql.Tx, op state.Operation) error {
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT document FROM resource_generations WHERE kind='Nepod' AND id=? AND generation=?", op.Resource.ID, op.Generation).Scan(&raw); err != nil {
		return err
	}
	resource, err := spec.DecodeJSON(raw)
	if err != nil {
		return err
	}
	n := resource.(*spec.Nepod)
	if n.Spec.Backup == nil {
		return nil
	}
	for _, id := range n.Spec.Backup.Destinations {
		var generation uint64
		if err = tx.QueryRowContext(ctx, "SELECT generation FROM resources WHERE kind='BackupDestination' AND id=?", id).Scan(&generation); err != nil {
			return err
		}
		requestID, err := newOperationID()
		if err != nil {
			return err
		}
		if _, err = insertDelivery(ctx, tx, "auto-"+requestID, id, generation, op.ID); err != nil {
			return err
		}
	}
	return nil
}

// EnqueueRepositoryReconcile uses the same bounded repair policy as Nepods.
func (s *Store) EnqueueRepositoryReconcile(ctx context.Context, id string, g uint64, now time.Time) (bool, error) {
	return s.enqueueReconcile(ctx, state.ResourceRef{Kind: spec.KindBackupRepository, ID: id}, g, now, "repository_reconcile_budget")
}
func (s *Store) ObserveRepository(ctx context.Context, id string, o RuntimeObservation) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO repository_observations SELECT ?,?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM resources WHERE kind='BackupRepository' AND id=? AND generation=?) ON CONFLICT(nepod_id) DO UPDATE SET generation=excluded.generation,container_id=excluded.container_id,state=excluded.state,health=excluded.health,error_code=excluded.error_code,observed_at=excluded.observed_at`, id, o.Generation, o.ContainerID, o.State, o.Health, o.ErrorCode, o.ObservedAt.UnixNano(), id, o.Generation)
	return err
}
func (s *Store) RepositoryObservation(ctx context.Context, id string) (*RuntimeObservation, error) {
	var o RuntimeObservation
	var ts int64
	err := s.db.QueryRowContext(ctx, "SELECT generation,container_id,state,health,error_code,observed_at FROM repository_observations WHERE nepod_id=?", id).Scan(&o.Generation, &o.ContainerID, &o.State, &o.Health, &o.ErrorCode, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	o.ObservedAt = time.Unix(0, ts).UTC()
	return &o, err
}

func (s *Store) PreviousDestination(ctx context.Context, id string, g uint64) (uint64, string, error) {
	var generation uint64
	var hash string
	err := s.db.QueryRowContext(ctx, "SELECT generation,repository_id FROM destination_repositories WHERE destination_id=? AND generation<? ORDER BY generation DESC LIMIT 1", id, g).Scan(&generation, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return generation, hash, err
}
