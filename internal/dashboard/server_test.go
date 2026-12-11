package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/store"
)

func fixture(t *testing.T) (Config, envelope) {
	t.Helper()
	// Keep socket paths short and use the real directory on both macOS and Linux.
	tmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(tmp, "union-ui-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := Config{Inventory: filepath.Join(dir, "hosts.json"), StateDir: filepath.Join(dir, "ui"), Address: "127.0.0.1:8787", Token: strings.Repeat("a", 64)}
	h := inventory.Host{Name: "a", Address: "192.0.2.1", User: "root", Port: 22, IdentityFile: "/private/key", KnownHostsFile: "/private/known_hosts"}
	if err = inventory.Add(cfg.Inventory, h); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../examples/vaultwarden-local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(doc)
	g := uint64(0)
	return cfg, envelope{Host: "a", Request: api.Request{APIVersion: api.Version, Method: api.Apply, RequestID: "ui-first", ExpectedGeneration: &g, Resource: raw}}
}
func invoke(t *testing.T, s *Server, method, path string, body any, code int) *httptest.ResponseRecorder {
	t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "http://"+s.cfg.Address+path, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != code {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	return w
}
func open(t *testing.T, cfg Config) *Server {
	t.Helper()
	s, e := New(cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func accepted(id string) api.Response {
	return api.Response{APIVersion: api.Version, RequestID: id, Result: json.RawMessage(`{"operationID":"op-test","generation":1,"status":"accepted"}`)}
}

func TestBrowserBoundary(t *testing.T) {
	cfg, _ := fixture(t)
	s := open(t, cfg)
	for _, test := range []struct {
		name, host, origin, site, auth string
		status                         int
	}{
		{"missing token", cfg.Address, "", "", "", 401},
		{"foreign origin", cfg.Address, "https://evil.example", "", cfg.Token, 403},
		{"DNS rebinding", "evil.example:8787", "", "", cfg.Token, 403},
		{"cross site", cfg.Address, "", "cross-site", cfg.Token, 403},
		{"authorized", cfg.Address, "http://" + cfg.Address, "same-origin", cfg.Token, 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://"+test.host+"/api/hosts", nil)
			r.Header.Set("Origin", test.origin)
			r.Header.Set("Sec-Fetch-Site", test.site)
			if test.auth != "" {
				r.Header.Set("Authorization", "Bearer "+test.auth)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatalf("got %d", w.Code)
			}
		})
	}
	w := invoke(t, s, "GET", "/", nil, 200)
	if !strings.Contains(w.Body.String(), "Инфраструктура") || strings.Contains(w.Body.String(), cfg.Token) {
		t.Fatal("invalid or token-leaking HTML")
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing browser protections")
	}
}

func TestDurableUnknownRequestRestartRetryAndIdentity(t *testing.T) {
	cfg, req := fixture(t)
	var calls atomic.Int32
	cfg.Call = func(_ context.Context, h inventory.Host, r api.Request) (api.Response, error) {
		calls.Add(1)
		b, e := os.ReadFile(filepath.Join(cfg.StateDir, r.RequestID+".json"))
		if e != nil || !bytes.Contains(b, []byte(r.RequestID)) {
			t.Fatal("SSH preceded durable intent")
		}
		if h.Address != "192.0.2.1" {
			t.Fatal("retry changed destination")
		}
		if calls.Load() == 1 {
			return api.Response{}, errors.New("lost accepted response with SECRET diagnostic")
		}
		return accepted(r.RequestID), nil
	}
	s := open(t, cfg)
	w := invoke(t, s, "POST", "/api/requests", req, 200)
	if strings.Contains(w.Body.String(), "SECRET") {
		t.Fatal("transport diagnostic leaked")
	}
	var row Record
	json.Unmarshal(w.Body.Bytes(), &row)
	if !row.Unknown || row.Response != nil {
		t.Fatal("lost response marked known")
	}
	if _, e := New(cfg); e == nil {
		t.Fatal("second journal owner accepted")
	}
	s.Close()
	// Inventory changes cannot silently redirect an uncertain command.
	inv, _ := inventory.Read(cfg.Inventory)
	inv.Hosts[0].Address = "192.0.2.99"
	b, _ := json.Marshal(inv)
	if e := os.WriteFile(cfg.Inventory, b, 0600); e != nil {
		t.Fatal(e)
	}
	s = open(t, cfg)
	w = invoke(t, s, "POST", "/api/requests/ui-first/retry", map[string]any{}, 200)
	json.Unmarshal(w.Body.Bytes(), &row)
	if row.Unknown || row.Response == nil {
		t.Fatal("retry not persisted")
	}
	invoke(t, s, "POST", "/api/requests", req, 200)
	if calls.Load() != 2 {
		t.Fatal("known command was sent again")
	}
	different := req
	g := uint64(1)
	different.Request.ExpectedGeneration = &g
	invoke(t, s, "POST", "/api/requests", different, 409)
	invoke(t, s, "GET", "/api/config?host=a&kind=Nepod&id=vault", nil, 404)
	inv.Hosts[0].Address = "192.0.2.1"
	b, _ = json.Marshal(inv)
	if e := os.WriteFile(cfg.Inventory, b, 0600); e != nil {
		t.Fatal(e)
	}
	config := invoke(t, s, "GET", "/api/config?host=a&kind=Nepod&id=vault", nil, 200)
	if !strings.Contains(config.Body.String(), `"generation":1`) {
		t.Fatal("accepted config not available")
	}
	info, _ := os.Stat(filepath.Join(cfg.StateDir, "ui-first.json"))
	if info.Mode().Perm() != 0600 {
		t.Fatal("journal not private")
	}
}
func TestConcurrentDuplicateAndReadOnlyMethods(t *testing.T) {
	cfg, req := fixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	cfg.Call = func(context.Context, inventory.Host, api.Request) (api.Response, error) {
		calls.Add(1)
		close(entered)
		<-release
		return accepted(req.Request.RequestID), nil
	}
	s := open(t, cfg)
	done := make(chan struct{})
	go func() { defer close(done); invoke(t, s, "POST", "/api/requests", req, 200) }()
	<-entered
	invoke(t, s, "POST", "/api/requests", req, 200)
	invoke(t, s, "POST", "/api/read", req, 400)
	read := req
	read.Request = api.Request{APIVersion: api.Version, Method: api.Status}
	invoke(t, s, "POST", "/api/requests", read, 400)
	close(release)
	<-done
	if calls.Load() != 1 {
		t.Fatal("concurrent duplicate executed")
	}
	invalid := req
	invalid.Request.RequestID = "invalid-spec"
	invalid.Request.Resource = json.RawMessage(`{}`)
	invoke(t, s, "POST", "/api/requests", invalid, 400)
	if len(s.journal.list()) != 1 {
		t.Fatal("invalid resource saved")
	}
}

func TestUIToRealUnixAgentAdmissionAndConflict(t *testing.T) {
	cfg, req := fixture(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(filepath.Dir(cfg.Inventory), "agent"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	socket := filepath.Join(filepath.Dir(cfg.Inventory), "agent.sock")
	srv, err := api.Start(socket, api.NewHandler(st, secrets.Checker{Directory: filepath.Join(filepath.Dir(cfg.Inventory), "agent", "secrets")}.Check, "ui-test"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()
	cfg.Call = func(ctx context.Context, _ inventory.Host, r api.Request) (api.Response, error) {
		return api.Call(ctx, socket, r)
	}
	s := open(t, cfg)
	w := invoke(t, s, "POST", "/api/requests", req, 200)
	var row Record
	json.Unmarshal(w.Body.Bytes(), &row)
	if row.Response == nil || row.Response.Error != nil {
		t.Fatalf("admission: %s", w.Body.String())
	}
	var a api.Accepted
	json.Unmarshal(row.Response.Result, &a)
	invoke(t, s, "POST", "/api/read", envelope{Host: "a", Request: api.Request{APIVersion: api.Version, Method: api.OperationGet, OperationID: a.OperationID}}, 200)
	w = invoke(t, s, "GET", "/api/hosts/a/status", nil, 200)
	if !strings.Contains(w.Body.String(), `"complete":true`) || !strings.Contains(w.Body.String(), `"generation":1`) {
		t.Fatal(w.Body.String())
	}
	req.Request.RequestID = "ui-stale"
	w = invoke(t, s, "POST", "/api/requests", req, 200)
	json.Unmarshal(w.Body.Bytes(), &row)
	if row.Response.Error == nil || row.Response.Error.Code != api.GenerationConflict {
		t.Fatal("stale generation accepted")
	}
	// Validation/import uses the same decoder and rejects embedded secret values in unrecognized fields.
	invoke(t, s, "POST", "/api/validate", map[string]string{"document": "kind: Nepod\nunknown: forbidden"}, 400)
}

func TestJournalFailurePreventsSSHAndOldUnknownRemainsVisible(t *testing.T) {
	cfg, req := fixture(t)
	var calls atomic.Int32
	cfg.Call = func(context.Context, inventory.Host, api.Request) (api.Response, error) {
		calls.Add(1)
		return accepted("unused"), nil
	}
	s := open(t, cfg)
	dir := s.journal.dir
	s.journal.dir = filepath.Join(dir, "missing")
	invoke(t, s, "POST", "/api/requests", req, 500)
	if calls.Load() != 0 {
		t.Fatal("mutation sent without durable intent")
	}
	s.journal.dir = dir
	host, _ := inventory.Lookup(cfg.Inventory, "a")
	old := Record{Host: host, Request: req.Request, CreatedAt: time.Now().Add(-time.Hour), Unknown: true}
	s.journal.records[req.Request.RequestID] = old
	for i := range 201 {
		row := old
		row.Unknown = false
		row.CreatedAt = time.Now().Add(time.Duration(i) * time.Second)
		row.Request.RequestID = fmt.Sprintf("new-%d", i)
		s.journal.records[row.Request.RequestID] = row
	}
	w := invoke(t, s, "GET", "/api/requests", nil, 200)
	var result struct {
		Records []Record `json:"records"`
	}
	json.Unmarshal(w.Body.Bytes(), &result)
	if len(result.Records) != 201 {
		t.Fatalf("got %d history records", len(result.Records))
	}
	if !result.Records[len(result.Records)-1].Unknown {
		t.Fatal("old unconfirmed request hidden")
	}
}

func TestUploadVaultArchive(t *testing.T) {
	cfg, _ := fixture(t)
	input := strings.Repeat("x", (1<<20)+64)
	calls := 0
	digest := strings.Repeat("a", 64)
	cfg.StageVault = func(ctx context.Context, h inventory.Host, id string, in io.Reader) (string, error) {
		calls++
		got, err := io.ReadAll(in)
		if err != nil || string(got) != input || h.Name != "a" || id != "vault" {
			t.Fatal("incorrect upload", len(got), err)
		}
		return digest, nil
	}
	s := open(t, cfg)
	for _, test := range []struct {
		token, kind string
		size        int64
		want        int
	}{
		{"", "application/gzip", int64(len(input)), 401},
		{cfg.Token, "application/json", int64(len(input)), 400},
		{cfg.Token, "application/gzip", 513 << 20, 413},
		{cfg.Token, "application/gzip", int64(len(input)), 200},
	} {
		r := httptest.NewRequest("POST", "http://"+cfg.Address+"/api/hosts/a/vault-import/vault", strings.NewReader(input))
		r.Header.Set("Authorization", "Bearer "+test.token)
		r.Header.Set("Content-Type", test.kind)
		r.ContentLength = test.size
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != test.want || (w.Code == 200 && !strings.Contains(w.Body.String(), digest)) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}
