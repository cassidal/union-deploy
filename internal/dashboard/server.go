// Package dashboard serves an embedded, authenticated loopback-only operator UI.
package dashboard

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/bootstrap"
	"uniondeploy/internal/fleet"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/store"
	"uniondeploy/internal/transport"
)

//go:embed assets/*
var assets embed.FS

type Config struct {
	StageVault  func(context.Context, inventory.Host, string, io.Reader) (string, error)
	Inventory   string
	StateDir    string
	Address     string // exact bound 127.0.0.1:port, including the allocated port
	Token       string
	Call        fleet.Caller
	AgentBundle string
	Install     bootstrap.Runner
	Uninstall   func(context.Context, inventory.Host) error
}
type Server struct {
	hostMu   sync.Mutex
	changing map[inventory.Host]bool
	cfg      Config
	journal  *journal
	handler  *http.ServeMux
	slots    chan struct{}
	installs *bootstrap.Manager
}

func New(cfg Config) (*Server, error) {
	if !strings.HasPrefix(cfg.Address, "127.0.0.1:") || len(cfg.Token) < 32 || !filepath.IsAbs(cfg.Inventory) || filepath.Clean(cfg.Inventory) != cfg.Inventory {
		return nil, errors.New("loopback address and strong token required")
	}
	j, err := openJournal(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if cfg.Call == nil {
		cfg.Call = transport.Call
	}
	if cfg.StageVault == nil {
		cfg.StageVault = transport.StageVault
	}
	if cfg.Uninstall == nil {
		cfg.Uninstall = bootstrap.Uninstall
	}
	s := &Server{changing: make(map[inventory.Host]bool), cfg: cfg, journal: j, slots: make(chan struct{}, 4)}
	if cfg.Install == nil {
		cfg.Install = (bootstrap.Installer{Bundle: cfg.AgentBundle, Call: cfg.Call}).Run
	}
	s.installs, err = bootstrap.Open(filepath.Join(cfg.StateDir, "installations"), cfg.Install)
	if err != nil {
		j.lock.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/hosts", s.hosts)
	mux.HandleFunc("POST /api/hosts", s.addHost)
	mux.HandleFunc("POST /api/hosts/{name}/remove", s.removeHost)
	mux.HandleFunc("POST /api/hosts/{name}/uninstall", s.uninstallAgent)
	mux.HandleFunc("GET /api/installations", s.installations)
	mux.HandleFunc("POST /api/hosts/{name}/install", s.installHost)
	mux.HandleFunc("POST /api/hosts/{name}/install/retry", s.retryInstall)
	mux.HandleFunc("GET /api/hosts/{name}/status", s.status)
	mux.HandleFunc("POST /api/read", s.read)
	mux.HandleFunc("GET /api/requests", s.history)
	mux.HandleFunc("POST /api/requests", s.submit)
	mux.HandleFunc("POST /api/requests/{id}/retry", s.retry)
	mux.HandleFunc("GET /api/config", s.config)
	mux.HandleFunc(vaultImportRoute, s.importVault)
	mux.HandleFunc("POST /api/validate", s.validate)
	files, _ := fs.Sub(assets, "assets")
	mux.Handle("GET /", http.FileServer(http.FS(files)))
	s.handler = mux
	return s, nil
}
func (s *Server) Close() error { s.installs.Close(); return s.journal.lock.Close() }
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	if r.Host != s.cfg.Address {
		fail(w, 403, "invalid_host")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+s.cfg.Address {
		fail(w, 403, "invalid_origin")
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
		fail(w, 403, "cross_site")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.cfg.Token)) != 1 {
			fail(w, 401, "session_required")
			return
		}
		limit := int64(1 << 20)
		if _, pattern := s.handler.Handler(r); pattern == vaultImportRoute {
			limit = backup.MaxImportBytes
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	s.handler.ServeHTTP(w, r)
}
func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, code int, message string) {
	reply(w, code, map[string]string{"error": message})
}
func decode(r *http.Request, v any) error {
	if r.Header.Get("Content-Type") != "application/json" {
		return errors.New("JSON required")
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("trailing input")
	}
	return nil
}
func (s *Server) hosts(w http.ResponseWriter, r *http.Request) {
	v, err := inventory.Read(s.cfg.Inventory)
	if err != nil {
		fail(w, 500, "inventory_read_failed")
		return
	}
	reply(w, 200, v)
}
func (s *Server) addHost(w http.ResponseWriter, r *http.Request) {
	var input struct {
		inventory.Host
		InstallAgent bool `json:"installAgent"`
	}
	if decode(r, &input) != nil || input.Host.Validate() != nil {
		fail(w, 400, "invalid_host_configuration")
		return
	}
	h := input.Host
	if !s.beginHostChange(w, h) {
		return
	}
	defer s.endHostChange(h)
	if inventory.Add(s.cfg.Inventory, h) != nil {
		fail(w, 409, "inventory_write_failed_or_duplicate")
		return
	}
	result := struct {
		inventory.Host
		Installation      *bootstrap.Job `json:"installation,omitempty"`
		InstallationError string         `json:"installationError,omitempty"`
	}{Host: h}
	if input.InstallAgent {
		job, err := s.installs.Start(h, false)
		if err != nil {
			result.InstallationError = err.Error()
		} else {
			result.Installation = &job
		}
	}
	reply(w, 201, result)
}

func (s *Server) installations(w http.ResponseWriter, r *http.Request) {
	reply(w, 200, map[string]any{"installations": s.installs.List()})
}
func (s *Server) installHost(w http.ResponseWriter, r *http.Request)  { s.startInstall(w, r, false) }
func (s *Server) retryInstall(w http.ResponseWriter, r *http.Request) { s.startInstall(w, r, true) }
func (s *Server) startInstall(w http.ResponseWriter, r *http.Request, retry bool) {
	var body struct {
		ReinstallMissing bool `json:"reinstallMissing"`
	}
	if decode(r, &body) != nil {
		fail(w, 400, "invalid_request")
		return
	}
	h, err := inventory.Lookup(s.cfg.Inventory, r.PathValue("name"))
	if err != nil {
		fail(w, 404, "host_not_found")
		return
	}
	if !s.beginHostChange(w, h) {
		return
	}
	defer s.endHostChange(h)
	if current, err := inventory.Lookup(s.cfg.Inventory, h.Name); err != nil || current != h {
		fail(w, 409, "host_changed")
		return
	}
	if body.ReinstallMissing {
		// A terminal success normally deduplicates future requests. Reopen it only
		// after a fresh SSH check confirms that this same host lost its agent.
		for _, j := range s.installs.List() {
			if j.Host != h || j.Status != "completed" {
				continue
			}
			_, err := s.call(r.Context(), h, api.Request{APIVersion: api.Version, Method: api.Status})
			if !errors.Is(err, transport.ErrAgentNotInstalled) {
				fail(w, 409, "agent_absence_unconfirmed")
				return
			}
			if err := s.installs.Forget(h.Name); err != nil {
				fail(w, 500, err.Error())
				return
			}
		}
	}
	job, err := s.installs.Start(h, retry)
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	reply(w, 202, job)
}

// Reserve both the inventory name and SSH endpoint across concurrent lifecycle requests.
func (s *Server) beginHostChange(w http.ResponseWriter, h inventory.Host) bool {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	for other := range s.changing {
		if other.Name == h.Name || (other.Address == h.Address && other.Port == h.Port) {
			fail(w, 409, "host_busy")
			return false
		}
	}
	s.changing[h] = true
	return true
}
func (s *Server) endHostChange(h inventory.Host) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	delete(s.changing, h)
}

func (s *Server) removeHost(w http.ResponseWriter, r *http.Request)     { s.remove(w, r, false) }
func (s *Server) uninstallAgent(w http.ResponseWriter, r *http.Request) { s.remove(w, r, true) }
func (s *Server) remove(w http.ResponseWriter, r *http.Request, uninstall bool) {
	var h inventory.Host
	if decode(r, &h) != nil || h.Validate() != nil || h.Name != r.PathValue("name") {
		fail(w, 400, "invalid_host_configuration")
		return
	}
	if !s.beginHostChange(w, h) {
		return
	}
	defer s.endHostChange(h)
	saved, err := inventory.Lookup(s.cfg.Inventory, h.Name)
	if err != nil {
		fail(w, 404, "host_not_found")
		return
	}
	if saved != h {
		fail(w, 409, "host_changed")
		return
	}
	jobs := s.installs.List()
	for _, j := range jobs {
		if (j.Host.Name == h.Name || (j.Host.Address == h.Address && j.Host.Port == h.Port)) && (j.Status == "running" || j.Status == "queued") {
			fail(w, 409, "installation_host_busy")
			return
		}
	}
	if uninstall {
		ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
		defer cancel()
		if err := s.cfg.Uninstall(ctx, saved); err != nil {
			code := "uninstall_failed"
			var f *bootstrap.Failure
			if errors.As(err, &f) {
				code = f.Code
			}
			fail(w, 502, code)
			return
		}
	}
	for _, j := range jobs {
		if j.Host.Name == h.Name || (uninstall && j.Host.Address == h.Address && j.Host.Port == h.Port) {
			if err := s.installs.Forget(j.Host.Name); err != nil {
				fail(w, 500, err.Error())
				return
			}
		}
	}
	if !uninstall {
		if err := inventory.Remove(s.cfg.Inventory, saved); err != nil {
			fail(w, 409, "inventory_remove_failed")
			return
		}
	}
	reply(w, 200, map[string]bool{"ok": true})
}
func (s *Server) call(ctx context.Context, h inventory.Host, req api.Request) (api.Response, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return api.Response{}, ctx.Err()
	}
	return s.cfg.Call(ctx, h, req)
}
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	h, err := inventory.Lookup(s.cfg.Inventory, r.PathValue("name"))
	if err != nil {
		fail(w, 404, "host_not_found")
		return
	}
	observation := fleet.CollectHost(r.Context(), h, s.call)
	if status := observation.Status; status != nil && !status.DockerProfileEnabled {
		// Older agents omit the image and profile. Match saved configurations
		// by host and generation; external resources keep their neutral label.
		unknown := make(map[string]*store.Summary)
		for i := range status.Resources {
			item := &status.Resources[i]
			if item.Ref.Kind == spec.KindNepod {
				unknown[item.Ref.ID] = item
			}
		}
		if len(unknown) > 0 {
			for _, row := range s.journal.list() {
				if row.Host != h || row.Request.Method != api.Apply || row.Response == nil || row.Response.Error != nil {
					continue
				}
				var doc spec.Nepod
				if json.Unmarshal(row.Request.Resource, &doc) != nil || doc.Kind != spec.KindNepod {
					continue
				}
				item := unknown[doc.Metadata.ID]
				var accepted api.Accepted
				if item == nil || json.Unmarshal(row.Response.Result, &accepted) != nil || item.Generation != accepted.Generation {
					continue
				}
				item.SetServiceProfile(doc.Spec)
				delete(unknown, doc.Metadata.ID)
				if len(unknown) == 0 {
					break
				}
			}
		}
	}
	reply(w, 200, observation)
}

type envelope struct {
	Host    string      `json:"host"`
	Request api.Request `json:"request"`
}

func (s *Server) read(w http.ResponseWriter, r *http.Request) {
	var v envelope
	if decode(r, &v) != nil {
		fail(w, 400, "invalid_request")
		return
	}
	if v.Request.Method != api.OperationGet && v.Request.Method != api.Status && v.Request.Method != api.Capabilities {
		fail(w, 400, "read_method_required")
		return
	}
	if _, err := api.EncodeRequest(v.Request); err != nil {
		fail(w, 400, "invalid_request")
		return
	}
	h, err := inventory.Lookup(s.cfg.Inventory, v.Host)
	if err != nil {
		fail(w, 404, "host_not_found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	response, err := s.call(ctx, h, v.Request)
	if err != nil {
		fail(w, 502, "agent_unavailable")
		return
	}
	reply(w, 200, response)
}
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	all := s.journal.list()
	rows := make([]Record, 0, min(len(all), 200))
	more := len(all) > 200
	for i, row := range all {
		// Unconfirmed intents remain actionable even after 200 newer commands.
		if i < 200 || row.Unknown {
			rows = append(rows, row)
		}
	}
	// Configuration documents live in a separate authenticated endpoint, not the activity feed.
	for i := range rows {
		rows[i].Request.Resource = nil
	}
	reply(w, 200, map[string]any{"records": rows, "more": more})
}
func (s *Server) config(w http.ResponseWriter, r *http.Request) {
	host, err := inventory.Lookup(s.cfg.Inventory, r.URL.Query().Get("host"))
	if err != nil {
		fail(w, 404, "host_not_found")
		return
	}
	var latest spec.Resource
	var generation uint64
	for _, row := range s.journal.list() {
		if row.Host != host || row.Request.Method != api.Apply || row.Response == nil || row.Response.Error != nil {
			continue
		}
		var accepted api.Accepted
		if json.Unmarshal(row.Response.Result, &accepted) != nil || accepted.Generation <= generation {
			continue
		}
		doc, err := spec.DecodeJSON(row.Request.Resource)
		if err != nil || doc.ResourceID() != r.URL.Query().Get("id") || string(doc.ResourceKind()) != r.URL.Query().Get("kind") {
			continue
		}
		latest = doc
		generation = accepted.Generation
	}
	if latest != nil {
		reply(w, 200, map[string]any{"resource": latest, "generation": generation})
		return
	}
	fail(w, 404, "configuration_not_saved_in_ui")
}

func (s *Server) validate(w http.ResponseWriter, r *http.Request) {
	var v struct {
		Document string `json:"document"`
	}
	if decode(r, &v) != nil {
		fail(w, 400, "invalid_request")
		return
	}
	doc, err := spec.Decode(strings.NewReader(v.Document))
	if err != nil {
		fail(w, 400, "invalid_resource")
		return
	}
	reply(w, 200, doc)
}
func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	var v envelope
	if decode(r, &v) != nil {
		fail(w, 400, "invalid_request")
		return
	}
	switch v.Request.Method {
	case api.Apply, api.BackupRun, api.BackupDeliver, api.RestoreVerify:
	default:
		fail(w, 400, "unsupported_action")
		return
	}
	raw, err := api.EncodeRequest(v.Request)
	if err != nil {
		fail(w, 400, "invalid_resource_or_request")
		return
	}
	// Normalize JSON before comparing retries, including resource object key order.
	var canonical any
	_ = json.Unmarshal(raw, &canonical)
	raw, _ = json.Marshal(canonical)
	j := s.journal
	j.mu.Lock()
	row, exists := j.records[v.Request.RequestID]
	if exists {
		old, _ := api.EncodeRequest(row.Request)
		_ = json.Unmarshal(old, &canonical)
		old, _ = json.Marshal(canonical)
		if row.Host.Name != v.Host || !bytes.Equal(old, raw) {
			j.mu.Unlock()
			fail(w, 409, "idempotency_conflict")
			return
		}
	} else {
		h, e := inventory.Lookup(s.cfg.Inventory, v.Host)
		if e != nil {
			j.mu.Unlock()
			fail(w, 404, "host_not_found")
			return
		}
		row = Record{Host: h, Request: v.Request, CreatedAt: time.Now().UTC(), Unknown: true}
		if j.save(row) != nil {
			j.mu.Unlock()
			fail(w, 500, "request_not_saved")
			return
		}
	}
	j.mu.Unlock()
	s.execute(w, r, row.Request.RequestID)
}
func (s *Server) retry(w http.ResponseWriter, r *http.Request) { s.execute(w, r, r.PathValue("id")) }
func (s *Server) execute(w http.ResponseWriter, r *http.Request, id string) {
	j := s.journal
	j.mu.Lock()
	row, ok := j.records[id]
	if !ok {
		j.mu.Unlock()
		fail(w, 404, "request_not_found")
		return
	}
	if row.Response != nil || j.busy[id] {
		j.mu.Unlock()
		reply(w, 200, row)
		return
	}
	j.busy[id] = true
	j.mu.Unlock()
	// A closed browser cancels the transport, but never erases the saved intent.
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	response, err := s.call(ctx, row.Host, row.Request)
	if err == nil && (response.Error == nil || response.Error.Code != api.Unavailable) {
		row.Response = &response
		row.Unknown = false
	}
	j.mu.Lock()
	delete(j.busy, id)
	err = j.save(row)
	j.mu.Unlock()
	if err != nil {
		fail(w, 500, "response_not_saved_retry_same_request")
		return
	}
	reply(w, 200, row)
}

const vaultImportRoute = "POST /api/hosts/{name}/vault-import/{id}"

func (s *Server) importVault(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if spec.ValidateID(id) != nil || r.Header.Get("Content-Type") != "application/gzip" || r.ContentLength == 0 {
		fail(w, 400, "vault_import_invalid")
		return
	}
	if r.ContentLength > backup.MaxImportBytes {
		fail(w, 413, "vault_import_size")
		return
	}
	host, err := inventory.Lookup(s.cfg.Inventory, r.PathValue("name"))
	if err != nil {
		fail(w, 404, "host_not_found")
		return
	}
	if !s.beginHostChange(w, host) {
		return
	}
	defer s.endHostChange(host)
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		fail(w, 429, "vault_import_busy")
		return
	}
	deadline := time.Now().Add(15 * time.Minute)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	digest, err := s.cfg.StageVault(ctx, host, id, r.Body)
	if err != nil {
		fail(w, 422, err.Error())
		return
	}
	reply(w, 200, map[string]string{"digest": digest})
}
