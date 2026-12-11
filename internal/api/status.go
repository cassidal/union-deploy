package api

import (
	"context"
	"encoding/json"
	"time"

	"uniondeploy/internal/hostinfo"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

// StatusResult extends v1 additively. ObservedAt is response time, not the age
// of cached runtime/staging observations or the capture time of backup data.
type StatusResult struct {
	VaultImportEnabled   bool                     `json:"vaultImportEnabled,omitempty"`
	DockerProfileEnabled bool                     `json:"dockerProfileEnabled,omitempty"`
	Issues               []state.Issue            `json:"issues,omitempty"`
	AgentVersion         string                   `json:"agentVersion"`
	Host                 *hostinfo.Observation    `json:"host,omitempty"`
	ObservedAt           time.Time                `json:"observedAt"`
	Resource             *store.Summary           `json:"resource,omitempty"`
	Resources            []store.Summary          `json:"resources"`
	Stats                store.Stats              `json:"stats"`
	Staging              *store.StagingStatus     `json:"staging"`
	Operations           []store.OperationSummary `json:"operations"`
	OperationsMore       bool                     `json:"operationsMore"`
	NextCursor           string                   `json:"nextCursor"`
	ExecutorEnabled      bool                     `json:"executorEnabled"`
	RuntimeEnabled       bool                     `json:"runtimeEnabled"`
	SchedulerEnabled     bool                     `json:"schedulerEnabled"`
}

func (h *Handler) status(ctx context.Context, r Request) (*StatusResult, error) {
	now := time.Now().UTC()
	v := &StatusResult{VaultImportEnabled: h.VaultImportEnabled, DockerProfileEnabled: true, AgentVersion: h.AgentVersion, ObservedAt: now, ExecutorEnabled: h.ExecutorEnabled, RuntimeEnabled: h.RuntimeEnabled, SchedulerEnabled: h.SchedulerEnabled}
	var err error
	v.Staging, err = h.Store.StagingStatus(ctx)
	if err != nil {
		return nil, err
	}
	v.Stats, err = h.Store.Stats(ctx)
	if err != nil {
		return nil, err
	}
	v.Operations, v.OperationsMore, err = h.Store.ActiveOperations(ctx, r.Target)
	if err != nil {
		return nil, err
	}
	if v.Staging != nil && v.Staging.ErrorCode != "" {
		v.Issues = append(v.Issues, state.NewIssue("staging", v.Staging.ErrorCode))
	}
	if h.HostInfo != nil {
		v.Host = h.HostInfo()
	}
	if r.Target != nil {
		resource, e := h.Store.Resource(ctx, *r.Target)
		if e != nil {
			return nil, e
		}
		m, e := h.Store.Maintenance(ctx, resource.Ref)
		if e != nil {
			return nil, e
		}
		v.Resource = &store.Summary{Ref: resource.Ref, Generation: resource.Generation, AppliedGeneration: resource.AppliedGeneration, Maintenance: m}
		if err = h.enrich(ctx, v.Resource, now); err != nil {
			return nil, err
		}
	} else {
		limit := int(r.Limit)
		if limit == 0 {
			limit = 100
		}
		after, _ := ParseCursor(r.Cursor)
		var more bool
		v.Resources, more, err = h.Store.Summaries(ctx, limit, after)
		if err != nil {
			return nil, err
		}
		pageBytes := 0
		for i := range v.Resources {
			if err = h.enrich(ctx, &v.Resources[i], now); err != nil {
				return nil, err
			}
			encoded, e := json.Marshal(v.Resources[i])
			if e != nil {
				return nil, e
			}
			pageBytes += len(encoded)
			if pageBytes > 700<<10 && i > 0 {
				v.Resources = v.Resources[:i]
				more = true
				break
			}
		}
		if more {
			last := v.Resources[len(v.Resources)-1].Ref
			v.NextCursor = string(last.Kind) + "/" + last.ID
		}
	}
	return v, nil
}

func (h *Handler) enrich(ctx context.Context, v *store.Summary, now time.Time) (err error) {
	v.LatestOperation, err = h.Store.LatestOperation(ctx, v.Ref)
	if err != nil {
		return err
	}
	switch v.Ref.Kind {
	case spec.KindBackupRepository:
		v.Runtime, err = h.Store.RepositoryObservation(ctx, v.Ref.ID)
		if err != nil {
			return err
		}
		if h.RepositorySpace != nil {
			v.Storage = h.RepositorySpace(ctx, v.Ref.ID)
		}
	case spec.KindNepod:
		raw, err := h.Store.Generation(ctx, v.Ref, v.Generation)
		if err != nil {
			return err
		}
		var doc spec.Nepod
		if err := json.Unmarshal(raw, &doc); err != nil {
			return err
		}
		v.SetServiceProfile(doc.Spec)
		v.Runtime, err = h.Store.RuntimeObservation(ctx, v.Ref.ID)
		if err != nil {
			return err
		}
		v.Schedule, err = h.Store.ScheduleStatus(ctx, v.Ref.ID)
		if err != nil {
			return err
		}
		v.Protection, err = h.Store.Protection(ctx, v.Ref, now)
		if err != nil {
			return err
		}
		v.ProtectionState = protectionState(v.Protection)
		v.LastRestoreCheck, err = h.Store.LatestRestoreCheck(ctx, v.Ref.ID, false)
		if err != nil {
			return err
		}
		v.LastVerifiedRestore, err = h.Store.LatestRestoreCheck(ctx, v.Ref.ID, true)
		if err != nil {
			return err
		}
	}
	v.Issues = summaryIssues(*v)
	return nil
}

func protectionState(items []store.Protection) string {
	if len(items) == 0 {
		return "unconfigured"
	}
	copies, fresh := 0, 0
	for _, v := range items {
		if v.CapturedAt != nil {
			copies++
		}
		if v.Fresh {
			fresh++
		}
	}
	if copies == 0 {
		return "no_copies"
	}
	if copies < len(items) {
		return "partial"
	}
	for _, v := range items {
		if v.ErrorCode == "clock_skew" {
			return "unknown"
		}
	}
	if fresh < len(items) {
		return "stale"
	}
	return "protected"
}

func summaryIssues(v store.Summary) []state.Issue {
	var out []state.Issue
	add := func(scope, code string) {
		if code != "" {
			out = append(out, state.NewIssue(scope, code))
		}
	}
	if v.Generation != v.AppliedGeneration {
		add("generation", "generation_pending")
	}
	if v.Runtime != nil {
		add("runtime", v.Runtime.ErrorCode)
		if v.Runtime.Health == "unhealthy" && v.Maintenance == nil {
			add("runtime", "health_not_ready")
		}
	}
	if v.Schedule != nil {
		add("schedule", v.Schedule.ErrorCode)
	}
	if v.Storage != nil {
		add("storage", v.Storage.ErrorCode)
	}
	if v.Ref.Kind == spec.KindNepod {
		if v.ProtectionState == "unconfigured" {
			add("backup", "no_backup_policy")
		}
		for _, p := range v.Protection {
			add(p.DestinationID, p.ErrorCode)
		}
		if v.LastVerifiedRestore == nil {
			add("restore", "restore_not_verified")
		}
		if v.LastRestoreCheck != nil {
			add("restore", v.LastRestoreCheck.ErrorCode)
		}
	}
	return out
}
