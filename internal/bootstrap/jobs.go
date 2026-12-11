// Package bootstrap prepares a host before the agent RPC endpoint exists.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"uniondeploy/internal/inventory"
	"uniondeploy/internal/privatefs"
)

var Steps = []string{"preflight", "bundle", "docker", "upload", "install", "verify"}

type Step struct {
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updatedAt"`
}
type Job struct {
	Host         inventory.Host `json:"host"`
	Status       string         `json:"status"`
	Attempt      int            `json:"attempt"`
	Steps        []Step         `json:"steps"`
	ErrorCode    string         `json:"errorCode,omitempty"`
	Warning      string         `json:"warning,omitempty"`
	BundleSHA256 string         `json:"bundleSHA256,omitempty"`
	UpdatedAt    time.Time      `json:"updatedAt"`
}
type Event struct{ Step, Status, Warning, BundleSHA256 string }
type Emit func(Event) error
type Runner func(context.Context, inventory.Host, string, Emit) error

type Manager struct {
	mu     sync.Mutex
	dir    string
	jobs   map[string]Job
	run    Runner
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed bool
	slots  chan struct{}
}

// The caller holds the UI state directory lock for this manager's lifetime.
func Open(dir string, run Runner) (*Manager, error) {
	if err := privatefs.Directory(dir); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{dir: dir, jobs: map[string]Job{}, run: run, ctx: ctx, cancel: cancel, slots: make(chan struct{}, 2)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		cancel()
		return nil, err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		f, err := privatefs.File(filepath.Join(dir, e.Name()), false)
		if err != nil {
			cancel()
			return nil, err
		}
		var j Job
		err = json.NewDecoder(f).Decode(&j)
		f.Close()
		if err != nil || j.Host.Validate() != nil || e.Name() != j.Host.Name+".json" {
			cancel()
			return nil, errors.New("invalid installation journal")
		}
		if j.Warning == "ubuntu_26_unvalidated" {
			j.Warning = ""
		}
		if j.Status == "running" || j.Status == "queued" {
			j.Status = "interrupted"
			j.ErrorCode = "installation_interrupted"
			for i := range j.Steps {
				if j.Steps[i].Status == "running" {
					j.Steps[i].Status = "interrupted"
				}
			}
			if err = m.save(j); err != nil {
				cancel()
				return nil, err
			}
		} else {
			m.jobs[j.Host.Name] = j
		}
	}
	return m, nil
}
func (m *Manager) Close() { m.mu.Lock(); m.closed = true; m.cancel(); m.mu.Unlock(); m.wg.Wait() }
func clone(j Job) Job     { j.Steps = append([]Step(nil), j.Steps...); return j }
func (m *Manager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.jobs))
	for _, j := range m.jobs {
		out = append(out, clone(j))
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Host.Name < out[k].Host.Name })
	return out
}

// A lost HTTP reply cannot start another attempt. Retry is explicit and only
// allowed for terminal failures. Connection metadata and bundle hash stay pinned.
func (m *Manager) Start(h inventory.Host, retry bool) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Job{}, errors.New("installation_closed")
	}
	if h.Validate() != nil {
		return Job{}, errors.New("invalid_host_configuration")
	}
	old, exists := m.jobs[h.Name]
	if exists && old.Host != h {
		return Job{}, errors.New("installation_host_changed")
	}
	if exists && (!retry || old.Status == "running" || old.Status == "queued" || old.Status == "completed") {
		return clone(old), nil
	}
	for _, j := range m.jobs {
		if j.Host.Address == h.Address && j.Host.Port == h.Port && (j.Status == "running" || j.Status == "queued") {
			return Job{}, errors.New("installation_host_busy")
		}
	}
	j := Job{Host: h, Status: "queued", Attempt: old.Attempt + 1, BundleSHA256: old.BundleSHA256}
	for _, name := range Steps {
		j.Steps = append(j.Steps, Step{Name: name, Status: "pending"})
	}
	if err := m.save(j); err != nil {
		return Job{}, errors.New("installation_journal_failed")
	}
	m.wg.Add(1)
	go m.execute(h.Name)
	return clone(m.jobs[h.Name]), nil
}

// Forget releases the saved attempt so a removed agent or host can be installed again.
func (m *Manager) Forget(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[name]
	if !ok {
		return nil
	}
	if j.Status == "running" || j.Status == "queued" {
		return errors.New("installation_host_busy")
	}
	if err := os.Remove(filepath.Join(m.dir, name+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("installation_journal_failed")
	}
	delete(m.jobs, name)
	if err := privatefs.SyncDir(m.dir); err != nil {
		return errors.New("installation_journal_failed")
	}
	return nil
}

func (m *Manager) save(j Job) error {
	j.UpdatedAt = time.Now().UTC()
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(m.dir, ".install-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(b); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(m.dir, j.Host.Name+".json")); err != nil {
		return err
	}
	if err = privatefs.SyncDir(m.dir); err != nil {
		return err
	}
	m.jobs[j.Host.Name] = j
	return nil
}
func (m *Manager) execute(name string) {
	defer m.wg.Done()
	ctx, cancel := context.WithTimeout(m.ctx, 45*time.Minute)
	defer cancel()
	var err error
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-ctx.Done():
		err = ctx.Err()
	}
	m.mu.Lock()
	j := clone(m.jobs[name])
	m.mu.Unlock()
	if err == nil {
		err = m.run(ctx, j.Host, j.BundleSHA256, func(e Event) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			current := clone(m.jobs[name])
			current.Status = "running"
			if e.Warning != "" {
				current.Warning = e.Warning
			}
			if e.BundleSHA256 != "" {
				current.BundleSHA256 = e.BundleSHA256
			}
			for i := range current.Steps {
				if current.Steps[i].Name == e.Step {
					current.Steps[i].Status = e.Status
					current.Steps[i].UpdatedAt = time.Now().UTC()
				}
			}
			if m.save(current) != nil {
				return errors.New("installation_journal_failed")
			}
			return nil
		})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j = clone(m.jobs[name])
	j.Status = "completed"
	if err != nil {
		j.Status = "failed"
		j.ErrorCode = errorCode(err)
		if m.ctx.Err() != nil {
			j.Status = "interrupted"
			j.ErrorCode = "installation_interrupted"
		}
		for i := range j.Steps {
			if j.Steps[i].Status == "running" {
				j.Steps[i].Status = j.Status
			}
		}
	}
	if m.save(j) != nil {
		j.Status = "failed"
		j.ErrorCode = "installation_journal_failed"
		m.jobs[name] = j
	}
}

// Never persist or send raw remote stderr (which can contain sensitive data).
func errorCode(err error) string {
	var e *Failure
	if errors.As(err, &e) {
		return e.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "installation_timeout"
	}
	if err != nil && err.Error() == "installation_journal_failed" {
		return err.Error()
	}
	return "installation_failed"
}

type Failure struct{ Code string }

func (e *Failure) Error() string { return e.Code }
