package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uniondeploy/internal/inventory"
)

func host() inventory.Host {
	return inventory.Host{Name: "a", Address: "192.0.2.1", User: "root", Port: 22, IdentityFile: "/private/key", KnownHostsFile: "/private/known_hosts"}
}
func privateDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "union-install-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}
func waitJob(t *testing.T, m *Manager, status string) Job {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		rows := m.List()
		if len(rows) > 0 && rows[0].Status == status {
			return rows[0]
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("expected %s: %+v", status, m.List())
	return Job{}
}
func TestDurableRetryAndDuplicateAdmission(t *testing.T) {
	d := privateDir(t)
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	runner := func(ctx context.Context, h inventory.Host, hash string, emit Emit) error {
		if h != host() {
			t.Error("endpoint changed")
		}
		var disk Job
		b, err := os.ReadFile(filepath.Join(d, "a.json"))
		if err != nil || json.Unmarshal(b, &disk) != nil || disk.Status != "queued" {
			t.Error("remote work preceded durable intent")
		}
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			if err := emit(Event{Step: "upload", Status: "running", BundleSHA256: "pinned"}); err != nil {
				return err
			}
			return errors.New("SECRET SSH stderr")
		}
		if hash != "pinned" {
			t.Error("lost bundle pin")
		}
		return emit(Event{Step: "verify", Status: "completed"})
	}
	m, err := Open(d, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Start(host(), false); err != nil {
		t.Fatal(err)
	}
	<-entered
	for range 5 {
		j, e := m.Start(host(), true)
		if e != nil || j.Attempt != 1 {
			t.Fatal(j, e)
		}
	}
	alias := host()
	alias.Name = "alias"
	if _, e := m.Start(alias, false); e == nil {
		t.Fatal("parallel alias admitted")
	}
	close(release)
	j := waitJob(t, m, "failed")
	if j.ErrorCode != "installation_failed" {
		t.Fatal(j)
	}
	m.Close()
	m, err = Open(d, runner)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	changed := host()
	changed.Address = "192.0.2.2"
	if _, e := m.Start(changed, true); e == nil {
		t.Fatal("retargeted retry")
	}
	if j, e := m.Start(host(), false); e != nil || j.Attempt != 1 {
		t.Fatal(j, e)
	}
	if _, e := m.Start(host(), true); e != nil {
		t.Fatal(e)
	}
	j = waitJob(t, m, "completed")
	if j.Attempt != 2 || calls.Load() != 2 {
		t.Fatal(j, calls.Load())
	}
	if _, e := m.Start(host(), true); e != nil {
		t.Fatal(e)
	}
	if calls.Load() != 2 {
		t.Fatal("repeated success")
	}
	b, _ := os.ReadFile(filepath.Join(d, "a.json"))
	if strings.Contains(string(b), "SECRET") {
		t.Fatal("leaked stderr")
	}
}
func TestCancelAndCrashBecomeRetryable(t *testing.T) {
	d := privateDir(t)
	entered := make(chan struct{})
	m, err := Open(d, func(ctx context.Context, _ inventory.Host, _ string, emit Emit) error {
		if e := emit(Event{Step: "docker", Status: "running"}); e != nil {
			return e
		}
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	m.Start(host(), false)
	<-entered
	m.Close()
	if j := m.List()[0]; j.Status != "interrupted" {
		t.Fatal(j)
	}
	// Simulate abrupt process death with a durable running step.
	j := m.List()[0]
	j.Status = "running"
	j.Warning = "ubuntu_26_unvalidated"
	j.Steps[2].Status = "running"
	b, _ := json.Marshal(j)
	os.WriteFile(filepath.Join(d, "a.json"), b, 0600)
	var calls atomic.Int32
	m, err = Open(d, func(context.Context, inventory.Host, string, Emit) error { calls.Add(1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if j := m.List()[0]; j.Status != "interrupted" || j.Steps[2].Status != "interrupted" || j.Warning != "" {
		t.Fatal(j)
	}
	if calls.Load() != 0 {
		t.Fatal("automatically resumed mutation")
	}
	m.Start(host(), true)
	waitJob(t, m, "completed")
}
