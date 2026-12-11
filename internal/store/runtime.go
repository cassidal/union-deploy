package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

var ErrLayout = errors.New("persistent data layout cannot change")

func (s *Store) DataLayout(ctx context.Context, id string) (string, error) {
	var layout string
	err := s.db.QueryRowContext(ctx, "SELECT layout FROM nepod_layout WHERE nepod_id=?", id).Scan(&layout)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return layout, err
}
func (s *Store) RuntimeOwner(ctx context.Context) (string, error) {
	var owner string
	err := s.db.QueryRowContext(ctx, "SELECT owner FROM runtime_identity WHERE singleton=1").Scan(&owner)
	return owner, err
}

type DataDirectory struct {
	ID            string
	Ready         bool
	Device, Inode uint64
}

func (s *Store) DataDirectories(ctx context.Context, id string) ([]DataDirectory, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT data_id,ready,device,inode FROM nepod_data WHERE nepod_id=? ORDER BY data_id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DataDirectory{}
	for rows.Next() {
		var d DataDirectory
		if err := rows.Scan(&d.ID, &d.Ready, &d.Device, &d.Inode); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *Store) ReserveLayout(ctx context.Context, id, layout string, ids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old string
	err = tx.QueryRowContext(ctx, "SELECT layout FROM nepod_layout WHERE nepod_id=?", id).Scan(&old)
	if err == nil {
		if old != layout {
			return ErrLayout
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO nepod_layout VALUES(?,?)", id, layout); err != nil {
		return err
	}
	for _, dataID := range ids {
		if _, err := tx.ExecContext(ctx, "INSERT INTO nepod_data(nepod_id,data_id) VALUES(?,?)", id, dataID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) MarkDataReady(ctx context.Context, id, dataID string, device, inode uint64) error {
	r, err := s.db.ExecContext(ctx, "UPDATE nepod_data SET ready=1,device=?,inode=? WHERE nepod_id=? AND data_id=? AND ready=0", device, inode, id, dataID)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n != 1 {
		return ErrOperationConflict
	}
	return err
}

type RuntimeObservation struct {
	Generation  uint64    `json:"generation"`
	ContainerID string    `json:"containerID,omitempty"`
	State       string    `json:"state"`
	Health      string    `json:"health"`
	ErrorCode   string    `json:"errorCode,omitempty"`
	ObservedAt  time.Time `json:"observedAt"`
}

func (s *Store) ObserveRuntime(ctx context.Context, id string, o RuntimeObservation) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO runtime_observations SELECT ?,?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM resources WHERE kind='Nepod' AND id=? AND generation=?)
 ON CONFLICT(nepod_id) DO UPDATE SET generation=excluded.generation,container_id=excluded.container_id,state=excluded.state,health=excluded.health,error_code=excluded.error_code,observed_at=excluded.observed_at`, id, o.Generation, o.ContainerID, o.State, o.Health, o.ErrorCode, o.ObservedAt.UnixNano(), id, o.Generation)
	return err
}
func (s *Store) RuntimeObservation(ctx context.Context, id string) (*RuntimeObservation, error) {
	var o RuntimeObservation
	var ts int64
	err := s.db.QueryRowContext(ctx, "SELECT generation,container_id,state,health,error_code,observed_at FROM runtime_observations WHERE nepod_id=?", id).Scan(&o.Generation, &o.ContainerID, &o.State, &o.Health, &o.ErrorCode, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	o.ObservedAt = time.Unix(0, ts).UTC()
	return &o, err
}

// EnqueueReconcile shares the same generation, queue and maintenance fence as
// apply. The transaction rechecks every precondition after external observation.
func (s *Store) EnqueueReconcile(ctx context.Context, id string, generation uint64, now time.Time) (bool, error) {
	return s.enqueueReconcile(ctx, state.ResourceRef{Kind: spec.KindNepod, ID: id}, generation, now, "reconcile_budget")
}
func (s *Store) enqueueReconcile(ctx context.Context, ref state.ResourceRef, generation uint64, now time.Time, budgetTable string) (bool, error) {
	id := ref.ID
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current, applied uint64
	var busy int
	if err := tx.QueryRowContext(ctx, "SELECT generation,applied_generation FROM resources WHERE kind=? AND id=?", ref.Kind, id).Scan(&current, &applied); err != nil {
		return false, err
	}
	if current != generation || applied != generation {
		return false, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM resource_maintenance WHERE kind=? AND resource_id=?)+(SELECT count(*) FROM operations WHERE kind=? AND resource_id=? AND status IN ('queued','running'))`, ref.Kind, id, ref.Kind, id).Scan(&busy); err != nil {
		return false, err
	}
	if busy != 0 {
		return false, nil
	}
	var saved uint64
	var attempts int
	var next int64
	err = tx.QueryRowContext(ctx, "SELECT generation,attempts,next_at FROM "+budgetTable+" WHERE nepod_id=?", id).Scan(&saved, &attempts, &next)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if saved != generation {
		attempts = 0
		next = 0
	}
	if attempts >= 3 {
		return false, ErrRepairLimit
	}
	if next > now.UnixNano() {
		return false, nil
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return false, err
	}
	opID := "op-" + hex.EncodeToString(token[:])
	requestID := "repair-" + hex.EncodeToString(token[:])
	if _, err := tx.ExecContext(ctx, `INSERT INTO operations(id,request_id,kind,resource_id,generation,type,status,created_at,updated_at) VALUES(?,?,?,?,?,'reconcile','queued',?,?)`, opID, requestID, ref.Kind, id, generation, now.UnixNano(), now.UnixNano()); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO operation_execution(operation_id) VALUES(?)", opID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+budgetTable+` VALUES(?,?,?,?) ON CONFLICT(nepod_id) DO UPDATE SET generation=excluded.generation,attempts=excluded.attempts,next_at=excluded.next_at`, id, generation, attempts+1, now.Add(30*time.Second).UnixNano()); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

var ErrRepairLimit = errors.New("automatic repair budget exhausted")
