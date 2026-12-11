package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func setup(t *testing.T) (*store.Store, string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "union-api-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s, err := store.Open(context.Background(), filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, filepath.Join(dir, "agent.sock"), filepath.Join(dir, "state", "secrets")
}
func serve(t *testing.T, s *store.Store, path string, check func(context.Context, []string) error) *Server {
	t.Helper()
	server, err := Start(path, NewHandler(s, check, "test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		server.Shutdown(ctx)
	})
	return server
}
func document(t *testing.T) *spec.Nepod {
	t.Helper()
	b, err := os.ReadFile("../../examples/vaultwarden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	n := r.(*spec.Nepod)
	n.Spec.Backup = nil
	return n
}
func mutationRequest(t *testing.T, id string, n *spec.Nepod, expected uint64) Request {
	t.Helper()
	b, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	return Request{APIVersion: Version, Method: Apply, RequestID: id, ExpectedGeneration: &expected, Resource: b}
}
func call(t *testing.T, path string, r Request) Response {
	t.Helper()
	response, err := Call(context.Background(), path, r)
	if err != nil {
		t.Fatal(err)
	}
	return response
}
func accepted(t *testing.T, r Response) Accepted {
	t.Helper()
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	var a Accepted
	if err := json.Unmarshal(r.Result, &a); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestRuntimeStatusIsScopedToNepodKind(t *testing.T) {
	s, path, _ := setup(t)
	serve(t, s, path, nil)
	ctx := context.Background()
	n := document(t)
	b, _ := json.Marshal(n)
	if _, err := s.Accept(ctx, "nepod", 0, b); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../examples/backup-repository.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resource, err := spec.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	repo := resource.(*spec.BackupRepository)
	repo.Metadata.ID = n.Metadata.ID
	b, _ = json.Marshal(repo)
	if _, err = s.Accept(ctx, "repository", 0, b); err != nil {
		t.Fatal(err)
	}
	if err = s.ObserveRuntime(ctx, n.Metadata.ID, store.RuntimeObservation{Generation: 1, State: "running", Health: "healthy", ObservedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []spec.Kind{spec.KindNepod, spec.KindBackupRepository} {
		response := call(t, path, Request{APIVersion: Version, Method: Status, Target: &state.ResourceRef{Kind: kind, ID: n.Metadata.ID}})
		if response.Error != nil {
			t.Fatal(response.Error)
		}
		var result struct {
			Resource store.Summary `json:"resource"`
		}
		if err := json.Unmarshal(response.Result, &result); err != nil {
			t.Fatal(err)
		}
		if (result.Resource.Runtime != nil) != (kind == spec.KindNepod) {
			t.Fatalf("runtime leaked to kind %s", kind)
		}
	}
}

func TestSocketApplyAdmissionRetryAndRedaction(t *testing.T) {
	s, path, secretDir := setup(t)
	checker := secrets.Checker{Directory: secretDir}
	serve(t, s, path, checker.Check)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket permissions: %v %v", info, err)
	}
	n := document(t)
	req := mutationRequest(t, "create-vault", n, 0)
	response := call(t, path, req)
	if response.Error == nil || response.Error.Code != ReferenceNotFound {
		t.Fatalf("missing secret: %+v", response)
	}
	stats, _ := s.Stats(context.Background())
	if stats.Resources != 0 || stats.Queued != 0 {
		t.Fatal("failed admission left durable state")
	}
	secret := filepath.Join(secretDir, "vault-admin-token")
	if err := os.WriteFile(secret, []byte("secret-value-never-log"), 0600); err != nil {
		t.Fatal(err)
	}
	first := accepted(t, call(t, path, req))
	if first.Status != "accepted" || first.Generation != 1 {
		t.Fatalf("bad acceptance: %+v", first)
	}
	if err := os.Remove(secret); err != nil {
		t.Fatal(err)
	}
	retry := accepted(t, call(t, path, req))
	if retry != first {
		t.Fatal("retry changed identity or rechecked missing secret")
	}
	req2 := req
	req2.RequestID = "stale-write"
	if got := call(t, path, req2); got.Error == nil || got.Error.Code != GenerationConflict {
		t.Fatal("stale generation accepted")
	}
	n.Spec.State = spec.StateSuspended
	if got := call(t, path, mutationRequest(t, req.RequestID, n, 0)); got.Error == nil || got.Error.Code != IdempotencyConflict {
		t.Fatal("changed requestID payload accepted")
	}
	for _, r := range []Request{{APIVersion: Version, Method: Status}, {APIVersion: Version, Method: Status, Target: &state.ResourceRef{Kind: spec.KindNepod, ID: "vault"}}, {APIVersion: Version, Method: OperationGet, OperationID: first.OperationID}, {APIVersion: Version, Method: Capabilities}} {
		result := call(t, path, r)
		if result.Error != nil {
			t.Fatal(result.Error)
		}
		for _, secret := range []string{"secret-value-never-log", "vault-admin-token", "https://vault.example.com", "ADMIN_TOKEN"} {
			if bytes.Contains(result.Result, []byte(secret)) {
				t.Fatal("configuration leaked in read API")
			}
		}
	}
	op, _ := s.Operation(context.Background(), first.OperationID)
	if op.Status != state.Queued {
		t.Fatal("stage 3 must not execute operations")
	}
}

func TestDestinationAdmissionAndPagination(t *testing.T) {
	s, path, secretDir := setup(t)
	check := secrets.Checker{Directory: secretDir}
	serve(t, s, path, check.Check)
	n := document(t)
	n.Spec.Container.Secrets = nil
	n.Spec.Backup = &spec.BackupPolicy{Method: "stop-and-copy", Every: "30m", Destinations: []string{"backup-b"}}
	req := mutationRequest(t, "vault-create", n, 0)
	if got := call(t, path, req); got.Error == nil || got.Error.Code != ReferenceNotFound {
		t.Fatal("missing destination accepted")
	}
	b, err := os.ReadFile("../../examples/backup-destination.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dest, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range spec.CollectReferences(dest).Secrets {
		if err := os.WriteFile(filepath.Join(secretDir, id), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(dest)
	zero := uint64(0)
	accepted(t, call(t, path, Request{APIVersion: Version, Method: Apply, RequestID: "dest-create", ExpectedGeneration: &zero, Resource: raw}))
	accepted(t, call(t, path, req))
	var page struct {
		Resources  []store.Summary `json:"resources"`
		NextCursor string          `json:"nextCursor"`
	}
	json.Unmarshal(call(t, path, Request{APIVersion: Version, Method: Status, Limit: 1}).Result, &page)
	if len(page.Resources) != 1 || page.NextCursor != "BackupDestination/backup-b" {
		t.Fatalf("bad first page: %+v", page)
	}
	json.Unmarshal(call(t, path, Request{APIVersion: Version, Method: Status, Limit: 1, Cursor: page.NextCursor}).Result, &page)
	if len(page.Resources) != 1 || page.Resources[0].Ref.ID != "vault" || page.NextCursor != "" {
		t.Fatalf("bad last page: %+v", page)
	}
}

func TestDisconnectedClientStillAcceptsAndShutdownDrains(t *testing.T) {
	s, path, _ := setup(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	check := func(ctx context.Context, _ []string) error {
		once.Do(func() { close(entered) })
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	server, err := Start(path, NewHandler(s, check, "test"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		server.Shutdown(ctx)
	}()
	n := document(t)
	req := mutationRequest(t, "lost-connection", n, 0)
	body, _ := EncodeRequest(req)
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "POST /v1/rpc HTTP/1.1\r\nHost: agent\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("request not admitted")
	}
	conn.Close()
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done <- server.Shutdown(ctx)
	}()
	select {
	case err := <-done:
		t.Fatalf("shutdown did not drain: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	stats, _ := s.Stats(context.Background())
	if stats.Queued != 1 || stats.Resources != 1 {
		t.Fatalf("disconnected request not durable: %+v", stats)
	}
	op, err := s.Accept(context.Background(), req.RequestID, 0, req.Resource)
	if err != nil {
		t.Fatal(err)
	}
	// Restart the Unix endpoint and retry through the full transport.
	serve(t, s, path, func(context.Context, []string) error { return fmt.Errorf("secret deleted") })
	if got := accepted(t, call(t, path, req)); got.OperationID != op.ID {
		t.Fatal("retry after restart created another operation")
	}
}

func TestSocketOwnershipAndStaleRecovery(t *testing.T) {
	s, path, _ := setup(t)
	check := func(context.Context, []string) error { return nil }
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(path, NewHandler(s, check, "test")); err == nil {
		t.Fatal("regular file replaced")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "keep" {
		t.Fatal("file damaged")
	}
	os.Remove(path)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	listener.Close()
	serve(t, s, path, check)
	if _, err := Start(path, NewHandler(s, check, "test")); err == nil {
		t.Fatal("second socket owner accepted")
	}
	if got := call(t, path, Request{APIVersion: Version, Method: Capabilities}); got.Error != nil {
		t.Fatal("second start damaged socket")
	}
}

func TestHTTPRejectsMalformedAndOversizedWithoutEcho(t *testing.T) {
	s, _, _ := setup(t)
	h := NewHandler(s, nil, "test")
	defer h.finish()
	for _, body := range []string{`{"apiVersion":"union/v1","method":"secret-value-never-log"}`, strings.Repeat(" ", 1<<20) + "x", `{"apiVersion":"union/v1","apiVersion":"union/v1","method":"status"}`} {
		req := httptest.NewRequest("POST", "/v1/rpc", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		result := httptest.NewRecorder()
		h.ServeHTTP(result, req)
		if result.Code < 400 || strings.Contains(result.Body.String(), "secret-value-never-log") {
			t.Fatal("unsafe rejection")
		}
	}
	stats, _ := s.Stats(context.Background())
	if stats.Resources != 0 {
		t.Fatal("malformed request mutated state")
	}
}

func TestResponseEnvelopeValidation(t *testing.T) {
	request := Request{APIVersion: Version, Method: Status}
	for _, body := range []string{`{"apiVersion":"union/v2","result":{}}`, `{"apiVersion":"union/v1","result":{},"error":{"code":"internal","message":"leak"}}`, `{"apiVersion":"union/v1","result":null}`, `{"apiVersion":"union/v1","requestID":"wrong","result":{}}`, `{"apiVersion":"union/v1","error":{"code":"unknown","message":"leak"}}`} {
		if _, err := DecodeResponse(strings.NewReader(body), request); err == nil {
			t.Fatal("invalid envelope accepted")
		}
	}
	response, err := DecodeResponse(strings.NewReader(`{"apiVersion":"union/v1","error":{"code":"internal","message":"secret-value-never-log"}}`), request)
	if err != nil || strings.Contains(response.Error.Message, "secret-value") {
		t.Fatal("remote error not sanitized")
	}
	_, err = DecodeResponse(io.LimitReader(strings.NewReader(strings.Repeat("x", 1<<20+1)), 1<<20+1), request)
	if err == nil {
		t.Fatal("oversized response accepted")
	}
}
