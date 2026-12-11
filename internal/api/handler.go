package api

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"sync"
	"time"

	"uniondeploy/internal/hostinfo"
	"uniondeploy/internal/repository"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/store"
)

type Handler struct {
	VaultImportEnabled bool
	HostInfo           func() *hostinfo.Observation
	RepositorySpace    func(context.Context, string) *repository.Space
	ExportRecovery     func(context.Context, string, []byte) (any, error)
	Store              *store.Store
	CheckSecrets       func(context.Context, []string) error
	AgentVersion       string
	ExecutorEnabled    bool
	RuntimeEnabled     bool
	SchedulerEnabled   bool
	work               context.Context
	cancel             context.CancelFunc
	mu                 sync.Mutex
	closing            bool
	active             sync.WaitGroup
	slots              chan struct{}
}

func NewHandler(s *store.Store, check func(context.Context, []string) error, version string) *Handler {
	ctx, cancel := context.WithCancel(context.Background())
	return &Handler{Store: s, CheckSecrets: check, AgentVersion: version, work: ctx, cancel: cancel, slots: make(chan struct{}, 32)}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		writeResponse(w, http.StatusServiceUnavailable, failure("", Unavailable))
		return
	}
	h.active.Add(1)
	h.mu.Unlock()
	defer h.active.Done()
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		writeResponse(w, http.StatusServiceUnavailable, failure("", Unavailable))
		return
	}
	if r.URL.Path != "/v1/rpc" || r.URL.RawQuery != "" {
		writeResponse(w, 404, failure("", NotFound))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeResponse(w, 405, failure("", InvalidRequest))
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeResponse(w, 415, failure("", InvalidRequest))
		return
	}
	req, err := DecodeRequest(r.Body)
	if err != nil {
		var e *Error
		if !errors.As(err, &e) {
			e = &Error{Code: InvalidRequest}
		}
		writeResponse(w, httpCode(e.Code), failure("", e.Code))
		return
	}
	// Admission has its own bounded lifetime. Closing SSH/the HTTP connection
	// cannot revoke a request after its complete, valid body reached this handler.
	ctx, cancel := context.WithTimeout(h.work, 10*time.Second)
	defer cancel()
	result, err := h.execute(ctx, *req)
	if err != nil {
		code := domainCode(err)
		writeResponse(w, httpCode(code), failure(req.RequestID, code))
		return
	}
	b, err := json.Marshal(result)
	if err != nil {
		writeResponse(w, 500, failure(req.RequestID, Internal))
		return
	}
	status := http.StatusOK
	if req.Method == Apply || req.Method == BackupRun || req.Method == RestoreVerify || req.Method == BackupDeliver {
		status = http.StatusAccepted
	}
	writeResponse(w, status, Response{APIVersion: Version, RequestID: req.RequestID, Result: b})
}

func (h *Handler) execute(ctx context.Context, r Request) (any, error) {
	switch r.Method {
	case RecoveryExport:
		if h.ExportRecovery == nil {
			return nil, errors.New("recovery unavailable")
		}
		return h.ExportRecovery(ctx, r.Target.ID, r.RecipientKey)
	case Capabilities:
		return map[string]any{"agentVersion": h.AgentVersion, "apiVersion": Version, "schemaVersion": store.SchemaVersion, "methods": []Method{RecoveryExport, Capabilities, Apply, BackupRun, BackupDeliver, RestoreVerify, Status, OperationGet}, "resourceKinds": []spec.Kind{spec.KindNepod, spec.KindBackupRepository, spec.KindBackupDestination}, "executorEnabled": h.ExecutorEnabled, "runtimeEnabled": h.RuntimeEnabled, "schedulerEnabled": h.SchedulerEnabled, "maxRequestBytes": 1 << 20, "maxPageSize": 200}, nil
	case BackupDeliver:
		op, err := h.Store.AcceptDelivery(ctx, r.RequestID, r.Target.ID, *r.ExpectedGeneration, r.BackupOperationID)
		if err != nil {
			return nil, err
		}
		return Accepted{OperationID: op.ID, Generation: op.Generation, Status: "accepted"}, nil
	case RestoreVerify:
		if r.DestinationID != "" {
			op, err := h.Store.AcceptRemoteRestore(ctx, r.RequestID, r.Target.ID, *r.ExpectedGeneration, store.RemoteRestoreSource{DestinationID: r.DestinationID, Generation: *r.DestinationGeneration, SnapshotID: r.SnapshotID})
			if err != nil {
				return nil, err
			}
			return Accepted{OperationID: op.ID, Generation: op.Generation, Status: "accepted"}, nil
		}
		op, err := h.Store.AcceptRestore(ctx, r.RequestID, r.Target.ID, *r.ExpectedGeneration, r.BackupOperationID)
		if err != nil {
			return nil, err
		}
		return Accepted{OperationID: op.ID, Generation: op.Generation, Status: "accepted"}, nil
	case BackupRun:
		op, err := h.Store.AcceptBackup(ctx, r.RequestID, r.Target.ID, *r.ExpectedGeneration)
		if err != nil {
			return nil, err
		}
		return Accepted{OperationID: op.ID, Generation: op.Generation, Status: "accepted"}, nil
	case Apply:
		op, err := h.Store.Admit(ctx, r.RequestID, *r.ExpectedGeneration, r.Resource, h.CheckSecrets)
		if err != nil {
			return nil, err
		}
		return Accepted{OperationID: op.ID, Generation: op.Generation, Status: "accepted"}, nil
	case Status:
		return h.status(ctx, r)
	case OperationGet:
		return h.Store.OperationView(ctx, r.OperationID)
	default:
		return nil, &Error{Code: InvalidRequest}
	}
}

func (h *Handler) stopAdmission() { h.mu.Lock(); h.closing = true; h.mu.Unlock() }
func (h *Handler) finish()        { h.cancel(); h.active.Wait() }

func domainCode(err error) Code {
	switch {
	case errors.Is(err, store.ErrCapacity):
		return Capacity
	case errors.Is(err, store.ErrBackupNotReady):
		return BackupNotReady
	case errors.Is(err, store.ErrNotApplied):
		return Conflict
	case errors.Is(err, store.ErrGenerationConflict):
		return GenerationConflict
	case errors.Is(err, store.ErrIdempotencyConflict):
		return IdempotencyConflict
	case errors.Is(err, store.ErrReferenceNotFound):
		return ReferenceNotFound
	case errors.Is(err, store.ErrNotFound):
		return NotFound
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return Unavailable
	default:
		return Internal
	}
}

func httpCode(code Code) int {
	switch code {
	case GenerationConflict, IdempotencyConflict, Conflict, Capacity:
		return 409
	case NotFound:
		return 404
	case ReferenceNotFound, BackupNotReady:
		return 422
	case Unavailable:
		return 503
	case RequestTooLarge:
		return 413
	case Internal:
		return 500
	default:
		return 400
	}
}

var messages = map[Code]string{
	Capacity:       "backup capacity limit reached",
	BackupNotReady: "completed local backup for this Nepod required", Conflict: "operation requires an idle, applied Nepod", InvalidRequest: "invalid request", UnsupportedVersion: "unsupported API version", InvalidResource: "invalid resource configuration",
	RequestTooLarge: "request exceeds size limit", GenerationConflict: "resource generation conflict", IdempotencyConflict: "requestID already used with different content",
	NotFound: "resource or operation not found", ReferenceNotFound: "required secret or backup destination is missing or unavailable", Unavailable: "agent unavailable; mutation outcome may be unknown; retry with the same requestID", Internal: "internal agent error",
}

func failure(id string, code Code) Response {
	return Response{APIVersion: Version, RequestID: id, Error: &Error{Code: code, Message: messages[code]}}
}
func Failure(id string, code Code) Response { return failure(id, code) }

func writeResponse(w http.ResponseWriter, status int, response Response) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response)
}
