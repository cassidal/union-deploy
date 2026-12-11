package store

import (
	"context"
	"database/sql"
	"errors"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

// Summary deliberately contains no resource document or environment values.
type Summary struct {
	ServiceProfile      string            `json:"serviceProfile,omitempty"`
	VolumeCount         *int              `json:"volumeCount,omitempty"`
	Issues              []state.Issue     `json:"issues,omitempty"`
	LatestOperation     *OperationSummary `json:"latestOperation,omitempty"`
	LastRestoreCheck    *RestoreCheck     `json:"lastRestoreCheck,omitempty"`
	LastVerifiedRestore *RestoreCheck     `json:"lastVerifiedRestore,omitempty"`
	ProtectionState     string            `json:"protectionState,omitempty"`

	Storage           *state.RepositoryStorage `json:"storage,omitempty"`
	Schedule          *ScheduleStatus          `json:"schedule,omitempty"`
	Protection        []Protection             `json:"protection,omitempty"`
	Runtime           *RuntimeObservation      `json:"runtime,omitempty"`
	Ref               state.ResourceRef        `json:"ref"`
	Generation        uint64                   `json:"generation"`
	AppliedGeneration uint64                   `json:"appliedGeneration"`
	Maintenance       *state.Maintenance       `json:"maintenance,omitempty"`
}

func (s *Summary) SetServiceProfile(n spec.NepodSpec) {
	s.ServiceProfile = spec.DockerProfile
	if n.IsVaultwarden() {
		s.ServiceProfile = "vaultwarden"
	}
	count := len(n.Data)
	s.VolumeCount = &count
}

func (s *Store) Summaries(ctx context.Context, limit int, after state.ResourceRef) ([]Summary, bool, error) {
	if limit < 1 || limit > 200 {
		return nil, false, errors.New("invalid page size")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.kind,r.id,r.generation,r.applied_generation,m.operation_id,m.generation,m.reason FROM resources r
        LEFT JOIN resource_maintenance m ON r.kind=m.kind AND r.id=m.resource_id
        WHERE r.kind>? OR (r.kind=? AND r.id>?) ORDER BY r.kind,r.id LIMIT ?`, after.Kind, after.Kind, after.ID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := make([]Summary, 0)
	for rows.Next() {
		var item Summary
		var owner, reason sql.NullString
		var generation sql.NullInt64
		if err := rows.Scan(&item.Ref.Kind, &item.Ref.ID, &item.Generation, &item.AppliedGeneration, &owner, &generation, &reason); err != nil {
			return nil, false, err
		}
		if owner.Valid {
			item.Maintenance = &state.Maintenance{OperationID: owner.String, Generation: uint64(generation.Int64), Reason: reason.String}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	return items, more, nil
}
