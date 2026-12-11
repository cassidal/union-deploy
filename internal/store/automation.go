package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

const MaxPendingBackups = 16
const MaxPendingDeliveries = 1024
const MaxDeliveryAttempts = 5

var ErrCapacity = errors.New("backup capacity limit")
var retryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute}

func stagingAvailable(ctx context.Context, q queryRower, id string) error {
	var n int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM staging_gc WHERE operation_id=?", id).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return ErrBackupNotReady
	}
	return nil
}
func deliveryCapacity(ctx context.Context, q queryRower, extra int) error {
	var n int
	err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM operations WHERE type='deliver' AND status IN ('queued','running'))+64*(SELECT count(*) FROM operations WHERE type='backup' AND status IN ('queued','running'))`).Scan(&n)
	if err != nil {
		return err
	}
	if n+extra > MaxPendingDeliveries {
		return ErrCapacity
	}
	return nil
}

// AutomationTick atomically advances interval slots and persistent delivery
// jobs. Missing intervals coalesce into one attempt; no in-memory retry budget.
func (s *Store) AutomationTick(ctx context.Context, now time.Time) error {
	if now.UnixNano() <= 0 {
		return errors.New("unsupported scheduler clock")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var last int64
	if err = tx.QueryRowContext(ctx, "SELECT last_tick FROM automation_clock WHERE id=1").Scan(&last); err != nil {
		return err
	}
	if now.UnixNano() < last {
		// Rebase deadlines after a backwards wall-clock step, including across restart.
		if _, err = tx.ExecContext(ctx, "UPDATE schedules SET next_run_at=min(next_run_at,?+every_ns),error_code='clock_rebased'", now.UnixNano()); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE delivery_jobs SET next_at=min(next_at,?) WHERE state='waiting'", now.Add(30*time.Minute).UnixNano()); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE operation_execution SET next_attempt_at=min(next_attempt_at,?) WHERE phase='retry'", now.Add(30*time.Second).UnixNano()); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE automation_clock SET last_tick=? WHERE id=1", now.UnixNano()); err != nil {
		return err
	}
	if err = s.scheduleDue(ctx, tx, now); err != nil {
		return err
	}
	if err = s.retryDue(ctx, tx, now); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) scheduleDue(ctx context.Context, tx *sql.Tx, now time.Time) error {
	type due struct {
		id                    string
		generation            uint64
		every, slot, sequence int64
	}
	rows, err := tx.QueryContext(ctx, "SELECT resource_id,generation,every_ns,next_run_at,run_sequence FROM schedules WHERE enabled=1 AND next_run_at<=? ORDER BY next_run_at,resource_id LIMIT 200", now.UnixNano())
	if err != nil {
		return err
	}
	var items []due
	for rows.Next() {
		var d due
		if err = rows.Scan(&d.id, &d.generation, &d.every, &d.slot, &d.sequence); err != nil {
			rows.Close()
			return err
		}
		items = append(items, d)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, d := range items {
		request := fmt.Sprintf("schedule-%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", d.id, d.generation, d.sequence+1))))[:63]
		var stagingCode string
		e := tx.QueryRowContext(ctx, "SELECT error_code FROM staging_observation WHERE id=1").Scan(&stagingCode)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var op state.Operation
		if stagingCode != "" {
			e = ErrCapacity
		} else {
			op, e = s.acceptLocalTx(ctx, tx, now, request, d.id, d.generation, "backup", "")
		}

		code := ""
		switch {
		case e == nil:
		case errors.Is(e, ErrNotApplied), errors.Is(e, ErrGenerationConflict):
			code = "schedule_busy_or_unapplied"
		case errors.Is(e, ErrCapacity):
			code = "schedule_capacity"
		default:
			return e
		}
		if _, err = tx.ExecContext(ctx, "UPDATE schedules SET run_sequence=run_sequence+1,next_run_at=?,last_run_at=?,last_operation_id=?,error_code=? WHERE resource_id=?", now.Add(time.Duration(d.every)).UnixNano(), now.UnixNano(), op.ID, code, d.id); err != nil {
			return err
		}
	}
	return nil
}
func retryable(code string) bool {
	switch code {
	case "remote_repository_unavailable", "remote_timeout", "remote_interrupted", "delivery_interrupted", "remote_insufficient_space":
		return true
	}
	return false
}
func (s *Store) retryDue(ctx context.Context, tx *sql.Tx, now time.Time) error {
	type job struct {
		root, latest, phase, code, source, dest, status, state string
		generation                                             uint64
		attempts                                               int
		next                                                   int64
	}
	rows, err := tx.QueryContext(ctx, `SELECT j.root_id,j.latest_id,j.state,j.attempts,j.next_at,b.phase,b.error_code,b.backup_operation_id,o.resource_id,o.generation,o.status
 FROM delivery_jobs j JOIN backup_deliveries b ON b.operation_id=j.latest_id JOIN operations o ON o.id=j.latest_id
 WHERE j.state IN ('active','waiting') AND o.status IN ('completed','failed','superseded')
 AND (j.state='active' OR (j.next_at<=? AND NOT EXISTS(SELECT 1 FROM operations busy WHERE busy.kind='BackupDestination' AND busy.resource_id=o.resource_id AND busy.status IN ('queued','running'))))
 ORDER BY j.next_at,j.root_id LIMIT 200`, now.UnixNano())
	if err != nil {
		return err
	}
	var items []job
	for rows.Next() {
		var j job
		if err = rows.Scan(&j.root, &j.latest, &j.state, &j.attempts, &j.next, &j.phase, &j.code, &j.source, &j.dest, &j.generation, &j.status); err != nil {
			rows.Close()
			return err
		}
		items = append(items, j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, j := range items {
		state, code, next := j.state, j.code, j.next
		if j.status == "completed" && j.phase == "completed" {
			state = "completed"
			code = ""
			next = 0
		} else if j.status == "superseded" || !retryable(j.code) {
			state = "stopped"
			next = 0
		} else if j.attempts >= MaxDeliveryAttempts {
			state = "exhausted"
			next = 0
		} else if j.state == "active" {
			state = "waiting"
			next = now.Add(retryDelays[j.attempts-1]).UnixNano()
		} else if j.next <= now.UnixNano() {
			if e := checkDestination(ctx, tx, j.dest, j.generation, true); e != nil {
				if !errors.Is(e, ErrGenerationConflict) && !errors.Is(e, ErrNotApplied) && !errors.Is(e, ErrReferenceNotFound) {
					return e
				}
				state = "stopped"
				code = "destination_changed"
				next = 0
			} else if e := stagingAvailable(ctx, tx, j.source); e != nil {
				if !errors.Is(e, ErrBackupNotReady) {
					return e
				}
				state = "stopped"
				code = "staging_unavailable"
				next = 0
			} else if e := deliveryCapacity(ctx, tx, 1); e != nil {
				if !errors.Is(e, ErrCapacity) {
					return e
				}
				continue
			} else {
				// One outstanding delivery per destination. Waiting jobs do not hold locks.
				var busy int
				if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM operations WHERE kind='BackupDestination' AND resource_id=? AND status IN ('queued','running')", j.dest).Scan(&busy); err != nil {
					return err
				}
				if busy != 0 {
					continue
				}
				request := fmt.Sprintf("retry-%s-%d", j.root, j.attempts+1)
				if _, err = insertDeliveryAttempt(ctx, tx, request, j.dest, j.generation, j.source, j.root, j.attempts+1); err != nil {
					return err
				}
				continue
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE delivery_jobs SET state=?,error_code=?,next_at=? WHERE root_id=?", state, code, next, j.root); err != nil {
			return err
		}
	}
	return nil
}

type DeliveryRetry struct {
	RootID    string     `json:"rootOperationID"`
	LatestID  string     `json:"latestOperationID"`
	Attempts  int        `json:"attempts"`
	State     string     `json:"state"`
	NextAt    *time.Time `json:"nextAttemptAt,omitempty"`
	ErrorCode string     `json:"errorCode,omitempty"`
}

func (s *Store) DeliveryRetry(ctx context.Context, id string) (*DeliveryRetry, error) {
	return readDeliveryRetry(ctx, s.db, id)
}
func readDeliveryRetry(ctx context.Context, q queryRower, id string) (*DeliveryRetry, error) {
	var v DeliveryRetry
	var next int64
	err := q.QueryRowContext(ctx, `SELECT j.root_id,j.latest_id,j.attempts,j.state,j.next_at,j.error_code FROM delivery_jobs j JOIN delivery_attempts a ON a.root_id=j.root_id WHERE a.operation_id=?`, id).Scan(&v.RootID, &v.LatestID, &v.Attempts, &v.State, &next, &v.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if next != 0 {
		v.NextAt = timePointer(next)
	}
	return &v, nil
}
func timePointer(n int64) *time.Time {
	if n == 0 {
		return nil
	}
	v := time.Unix(0, n).UTC()
	return &v
}

type ScheduleStatus struct {
	Enabled         bool       `json:"enabled"`
	Generation      uint64     `json:"generation"`
	Every           string     `json:"every"`
	NextRunAt       *time.Time `json:"nextRunAt,omitempty"`
	LastRunAt       *time.Time `json:"lastRunAt,omitempty"`
	LastOperationID string     `json:"lastOperationID,omitempty"`
	ErrorCode       string     `json:"errorCode,omitempty"`
}

func (s *Store) ScheduleStatus(ctx context.Context, id string) (*ScheduleStatus, error) {
	var v ScheduleStatus
	var every, next, last int64
	err := s.db.QueryRowContext(ctx, "SELECT enabled,generation,every_ns,next_run_at,last_run_at,last_operation_id,error_code FROM schedules WHERE resource_id=?", id).Scan(&v.Enabled, &v.Generation, &every, &next, &last, &v.LastOperationID, &v.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.Every = time.Duration(every).String()
	v.NextRunAt = timePointer(next)
	v.LastRunAt = timePointer(last)
	return &v, nil
}

// Only the original captured time determines freshness, never upload completion.
type Protection struct {
	SnapshotID  string            `json:"snapshotID,omitempty"`
	DeliveredAt *time.Time        `json:"deliveredAt,omitempty"`
	Delivery    *DeliveryProgress `json:"delivery,omitempty"`

	DestinationID string     `json:"destinationID"`
	CapturedAt    *time.Time `json:"dataCapturedAt,omitempty"`
	AgeSeconds    *int64     `json:"ageSeconds,omitempty"`
	Fresh         bool       `json:"fresh"`
	ErrorCode     string     `json:"errorCode,omitempty"`
}

func (s *Store) Protection(ctx context.Context, ref state.ResourceRef, now time.Time) ([]Protection, error) {
	resource, err := s.Resource(ctx, ref)
	if err != nil {
		return nil, err
	}
	n, err := decodeBackupPolicy(resource.Document)
	if err != nil {
		return nil, err
	}
	if n.Spec.Backup == nil {
		return nil, nil
	}
	every, _ := time.ParseDuration(n.Spec.Backup.Every)
	out := []Protection{}
	for _, id := range n.Spec.Backup.Destinations {
		var captured, delivered int64
		var snapshot string
		err = s.db.QueryRowContext(ctx, `SELECT b.captured_at,d.delivered_at,d.snapshot_id FROM backup_deliveries d JOIN operations o ON o.id=d.operation_id JOIN local_backups b ON b.operation_id=d.backup_operation_id JOIN operations src ON src.id=b.operation_id JOIN resources dest ON dest.kind='BackupDestination' AND dest.id=o.resource_id AND dest.generation=o.generation WHERE d.phase='completed' AND o.status='completed' AND src.resource_id=? AND o.resource_id=? ORDER BY b.captured_at DESC,d.delivered_at DESC,o.id DESC LIMIT 1`, ref.ID, id).Scan(&captured, &delivered, &snapshot)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		v := Protection{DestinationID: id, CapturedAt: timePointer(captured), SnapshotID: snapshot, DeliveredAt: timePointer(delivered)}
		v.Delivery, err = s.latestDeliveryProgress(ctx, ref.ID, id)
		if err != nil {
			return nil, err
		}
		if captured == 0 {
			v.ErrorCode = "no_remote_backup"
		} else if captured > now.UnixNano() {
			v.ErrorCode = "clock_skew"
		} else {
			age := int64(now.Sub(*v.CapturedAt) / time.Second)
			v.AgeSeconds = &age
			v.Fresh = now.Sub(*v.CapturedAt) <= 2*every
			if !v.Fresh {
				v.ErrorCode = "backup_stale"
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func decodeBackupPolicy(raw []byte) (*spec.Nepod, error) {
	v, e := spec.DecodeJSON(raw)
	if e != nil {
		return nil, e
	}
	n, ok := v.(*spec.Nepod)
	if !ok {
		return nil, ErrNotFound
	}
	return n, nil
}

// DeliveryProgress reports the newest job for the current destination generation.
// It is separate from the newest successfully captured data above.
type DeliveryProgress struct {
	OperationID   string     `json:"operationID"`
	State         string     `json:"state"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	ErrorCode     string     `json:"errorCode,omitempty"`
	NextAction    string     `json:"nextAction,omitempty"`
}

func (s *Store) latestDeliveryProgress(ctx context.Context, nepod, destination string) (*DeliveryProgress, error) {
	var v DeliveryProgress
	var next int64
	err := s.db.QueryRowContext(ctx, `SELECT j.latest_id,j.state,j.attempts,j.next_at,j.error_code FROM delivery_jobs j JOIN backup_deliveries d ON d.operation_id=j.latest_id JOIN operations o ON o.id=j.latest_id JOIN operations src ON src.id=d.backup_operation_id JOIN resources dest ON dest.kind='BackupDestination' AND dest.id=o.resource_id AND dest.generation=o.generation WHERE src.resource_id=? AND o.resource_id=? ORDER BY o.rowid DESC LIMIT 1`, nepod, destination).Scan(&v.OperationID, &v.State, &v.Attempts, &next, &v.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v.NextAttemptAt = timePointer(next)
	code := v.ErrorCode
	if v.State == "exhausted" {
		code = "retry_exhausted"
	}
	v.NextAction = state.NextAction(code)
	return &v, nil
}
