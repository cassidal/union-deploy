// Package state defines persisted resources, operations and observation records.
package state

import (
	"encoding/json"
	"time"

	"uniondeploy/internal/spec"
)

type OperationStatus string

const (
	Queued     OperationStatus = "queued"
	Running    OperationStatus = "running"
	Completed  OperationStatus = "completed"
	Partial    OperationStatus = "partial"
	Failed     OperationStatus = "failed"
	Superseded OperationStatus = "superseded"
)

type ResourceRef struct {
	Kind spec.Kind `json:"kind"`
	ID   string    `json:"id"`
}

type Operation struct {
	ID         string          `json:"id"`
	RequestID  string          `json:"requestID"`
	Resource   ResourceRef     `json:"resource"`
	Generation uint64          `json:"generation"`
	Revision   uint64          `json:"revision"`
	Type       string          `json:"type"`
	Status     OperationStatus `json:"status"`
	Step       string          `json:"step"`
	CreatedAt  time.Time       `json:"createdAt"`
	UpdatedAt  time.Time       `json:"updatedAt"`
	ErrorCode  string          `json:"errorCode,omitempty"`
}

type Resource struct {
	Ref               ResourceRef     `json:"ref"`
	Generation        uint64          `json:"generation"`
	AppliedGeneration uint64          `json:"appliedGeneration"`
	Document          json.RawMessage `json:"document"`
}

// OperationStep is an append-only journal entry. A running entry records intent
// before an external action. A later entry records its observed outcome.
type OperationStep struct {
	Sequence   uint64          `json:"sequence"`
	Name       string          `json:"name"`
	Status     OperationStatus `json:"status"`
	ErrorCode  string          `json:"errorCode,omitempty"`
	RecordedAt time.Time       `json:"recordedAt"`
	Phase      string          `json:"phase,omitempty"`
	StepIndex  int             `json:"stepIndex"`
	Attempt    int             `json:"attempt"`
}

// Execution is a durable checkpoint. Intent never means an external effect
// happened, and a timeout never means it did not happen.
type Execution struct {
	PlanID        string     `json:"planID,omitempty"`
	StepIndex     int        `json:"stepIndex"`
	Phase         string     `json:"phase"`
	Attempts      int        `json:"attempts"`
	Checks        int        `json:"checks"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	ErrorCode     string     `json:"errorCode,omitempty"`
}

type Maintenance struct {
	OperationID string `json:"operationID"`
	Generation  uint64 `json:"generation"`
	Reason      string `json:"reason"`
}

type Schedule struct {
	Resource   ResourceRef   `json:"resource"`
	Generation uint64        `json:"generation"`
	Every      time.Duration `json:"every"`
	NextRunAt  time.Time     `json:"nextRunAt"`
	Enabled    bool          `json:"enabled"`
}

type Delivery struct {
	DestinationID string          `json:"destinationID"`
	Status        OperationStatus `json:"status"`
	SnapshotID    string          `json:"snapshotID,omitempty"`
	Attempts      uint32          `json:"attempts"`
	DeliveredAt   *time.Time      `json:"deliveredAt,omitempty"`
	NextAttemptAt *time.Time      `json:"nextAttemptAt,omitempty"`
	ErrorCode     string          `json:"errorCode,omitempty"`
}

type BackupRun struct {
	ID              string          `json:"id"`
	NepodID         string          `json:"nepodID"`
	Generation      uint64          `json:"generation"`
	ManifestVersion string          `json:"manifestVersion"`
	Status          OperationStatus `json:"status"`
	DataCapturedAt  *time.Time      `json:"dataCapturedAt,omitempty"`
	StagingReady    bool            `json:"stagingReady"`
	Deliveries      []Delivery      `json:"deliveries"`
}
