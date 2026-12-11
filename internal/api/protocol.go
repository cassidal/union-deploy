// Package api defines the local HTTP/JSON protocol and Unix-socket transport.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/wire"
)

const Version = "union/v1"

type Code string

const (
	Capacity            Code = "capacity_exceeded"
	BackupNotReady      Code = "backup_not_ready"
	Conflict            Code = "resource_busy_or_unapplied"
	InvalidRequest      Code = "invalid_request"
	UnsupportedVersion  Code = "unsupported_version"
	InvalidResource     Code = "invalid_resource"
	RequestTooLarge     Code = "request_too_large"
	GenerationConflict  Code = "generation_conflict"
	IdempotencyConflict Code = "idempotency_conflict"
	NotFound            Code = "not_found"
	ReferenceNotFound   Code = "reference_not_found"
	Unavailable         Code = "unavailable"
	Internal            Code = "internal"
)

type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

type Method string

const (
	RecoveryExport Method = "recovery.export"
	Capabilities   Method = "capabilities"
	Apply          Method = "apply"
	BackupRun      Method = "backup.run"
	BackupDeliver  Method = "backup.deliver"
	RestoreVerify  Method = "restore.verify"
	Status         Method = "status"
	OperationGet   Method = "operation.get"
)

// ExpectedGeneration is a pointer so a missing precondition differs from
// explicit zero (creation). RequestID is required only for mutating requests.
type Request struct {
	RecipientKey          []byte             `json:"recipientKey,omitempty"`
	DestinationID         string             `json:"destinationID,omitempty"`
	DestinationGeneration *uint64            `json:"destinationGeneration,omitempty"`
	SnapshotID            string             `json:"snapshotID,omitempty"`
	APIVersion            string             `json:"apiVersion"`
	Method                Method             `json:"method"`
	RequestID             string             `json:"requestID,omitempty"`
	ExpectedGeneration    *uint64            `json:"expectedGeneration,omitempty"`
	Resource              json.RawMessage    `json:"resource,omitempty"`
	Target                *state.ResourceRef `json:"target,omitempty"`
	BackupOperationID     string             `json:"backupOperationID,omitempty"`
	OperationID           string             `json:"operationID,omitempty"`
	Limit                 uint16             `json:"limit,omitempty"`
	Cursor                string             `json:"cursor,omitempty"`
}

type Accepted struct {
	OperationID string `json:"operationID"`
	Generation  uint64 `json:"generation"`
	Status      string `json:"status"` // accepted, not ready
}

type Response struct {
	APIVersion string          `json:"apiVersion"`
	RequestID  string          `json:"requestID,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      *Error          `json:"error,omitempty"`
}

func DecodeRequest(r io.Reader) (*Request, error) {
	b, err := wire.Read(r)
	if err != nil {
		code := InvalidRequest
		if errors.Is(err, wire.ErrTooLarge) {
			code = RequestTooLarge
		}
		return nil, &Error{Code: code, Message: err.Error()}
	}
	var req Request
	if err := wire.DecodeJSON(b, &req); err != nil {
		return nil, &Error{Code: InvalidRequest, Message: err.Error()}
	}
	if req.APIVersion != Version {
		return nil, &Error{Code: UnsupportedVersion, Message: "unsupported protocol apiVersion"}
	}
	if err := validateRequest(req); err != nil {
		return nil, err
	}
	return &req, nil
}

func validateRequest(r Request) error {
	invalid := func(message string) error { return &Error{Code: InvalidRequest, Message: message} }
	if len(r.RecipientKey) != 0 && r.Method != RecoveryExport {
		return invalid("recipientKey is only supported for recovery.export")
	}
	if (r.Limit != 0 || r.Cursor != "") && (r.Method != Status || r.Target != nil) {
		return invalid("pagination is only supported for untargeted status")
	}
	if r.Limit > 200 {
		return invalid("maximum page size is 200")
	}
	if r.Cursor != "" {
		if _, err := ParseCursor(r.Cursor); err != nil {
			return invalid("invalid status cursor")
		}
	}
	remote := r.DestinationID != "" || r.DestinationGeneration != nil || r.SnapshotID != ""
	if remote && r.Method != RestoreVerify {
		return invalid("remote source is only supported for restore.verify")
	}
	if r.BackupOperationID != "" && r.Method != RestoreVerify && r.Method != BackupDeliver {
		return invalid("backupOperationID is not supported for this method")
	}
	if r.Method == RestoreVerify {
		if remote {
			if r.BackupOperationID != "" || spec.ValidateID(r.DestinationID) != nil || r.DestinationGeneration == nil || *r.DestinationGeneration == 0 || *r.DestinationGeneration >= math.MaxInt64 || !spec.ValidSHA256(r.SnapshotID) {
				return invalid("restore.verify requires exactly one complete source")
			}
		} else if spec.ValidateID(r.BackupOperationID) != nil {
			return invalid("restore.verify requires backupOperationID")
		}
	}
	if r.Method == BackupDeliver && spec.ValidateID(r.BackupOperationID) != nil {
		return invalid("backup.deliver requires backupOperationID")
	}
	if r.Method == BackupRun || r.Method == RestoreVerify || r.Method == BackupDeliver {
		kind := spec.KindNepod
		if r.Method == BackupDeliver {
			kind = spec.KindBackupDestination
		}
		if spec.ValidateID(r.RequestID) != nil || r.ExpectedGeneration == nil || *r.ExpectedGeneration == 0 || *r.ExpectedGeneration >= math.MaxInt64 || r.Target == nil || r.Target.Kind != kind || spec.ValidateID(r.Target.ID) != nil || len(r.Resource) != 0 || r.OperationID != "" {
			return invalid("invalid operation preconditions")
		}
		return nil
	}
	if r.Method == Apply {
		if spec.ValidateID(r.RequestID) != nil || r.ExpectedGeneration == nil || r.Target != nil || r.OperationID != "" {
			return invalid("apply requires requestID and expectedGeneration; target and operationID are not allowed")
		}
		if *r.ExpectedGeneration >= math.MaxInt64 {
			return invalid("expectedGeneration exceeds supported range")
		}
		if _, err := spec.DecodeJSON(r.Resource); err != nil {
			return &Error{Code: InvalidResource, Message: err.Error()}
		}
		return nil
	}
	if r.RequestID != "" || r.ExpectedGeneration != nil || len(r.Resource) != 0 {
		return invalid("read requests must not contain mutation fields")
	}
	switch r.Method {
	case RecoveryExport:
		if len(r.RecipientKey) != 32 || r.Target == nil || r.Target.Kind != spec.KindNepod || spec.ValidateID(r.Target.ID) != nil || r.OperationID != "" {
			return invalid("recovery.export requires Nepod and recipientKey")
		}
	case Capabilities:
		if r.Target != nil || r.OperationID != "" {
			return invalid("capabilities does not accept a target")
		}
	case Status:
		if r.OperationID != "" {
			return invalid("status does not accept operationID")
		}
		if r.Target != nil && (!spec.ValidKind(r.Target.Kind) || spec.ValidateID(r.Target.ID) != nil) {
			return invalid("invalid status target")
		}
	case OperationGet:
		if r.Target != nil || spec.ValidateID(r.OperationID) != nil {
			return invalid("operation.get requires operationID and no target")
		}
	default:
		return invalid("unsupported method")
	}
	return nil
}

func ParseCursor(value string) (state.ResourceRef, error) {
	if value == "" {
		return state.ResourceRef{}, nil
	}
	kind, id, ok := strings.Cut(value, "/")
	if !ok || !spec.ValidKind(spec.Kind(kind)) || spec.ValidateID(id) != nil {
		return state.ResourceRef{}, errors.New("invalid cursor")
	}
	return state.ResourceRef{Kind: spec.Kind(kind), ID: id}, nil
}
