package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"uniondeploy/internal/api"
	"uniondeploy/internal/bootstrap"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/transport"
)

func installationState(t *testing.T, s *Server, state string) bootstrap.Job {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		w := invoke(t, s, "GET", "/api/installations", nil, 200)
		var v struct {
			Installations []bootstrap.Job `json:"installations"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		if len(v.Installations) > 0 && v.Installations[0].Status == state {
			return v.Installations[0]
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("installation did not reach " + state)
	return bootstrap.Job{}
}
func TestAddHostInstallationAndRestartRetry(t *testing.T) {
	cfg, _ := fixture(t)
	var calls atomic.Int32
	cfg.Install = func(_ context.Context, h inventory.Host, _ string, emit bootstrap.Emit) error {
		saved, err := inventory.Lookup(cfg.Inventory, h.Name)
		if err != nil || saved != h {
			t.Error("host not saved before install")
		}
		if _, e := os.Stat(filepath.Join(cfg.StateDir, "installations", h.Name+".json")); e != nil {
			t.Error("install not durable")
		}
		if err := emit(bootstrap.Event{Step: "upload", Status: "running"}); err != nil {
			return err
		}
		if calls.Add(1) == 1 {
			return errors.New("PRIVATE REMOTE STDERR")
		}
		return emit(bootstrap.Event{Step: "verify", Status: "completed"})
	}
	s := open(t, cfg)
	inv, _ := inventory.Read(cfg.Inventory)
	h := inv.Hosts[0]
	h.Name = "new-vps"
	invoke(t, s, "POST", "/api/hosts", struct {
		inventory.Host
		InstallAgent bool `json:"installAgent"`
	}{h, true}, 201)
	j := installationState(t, s, "failed")
	if j.Host.Name != h.Name || j.Attempt != 1 || j.ErrorCode != "installation_failed" {
		t.Fatal(j)
	}
	s.Close()
	s = open(t, cfg)
	invoke(t, s, "POST", "/api/hosts/new-vps/install", map[string]any{}, 202)
	if calls.Load() != 1 {
		t.Fatal("ordinary duplicate started retry")
	}
	invoke(t, s, "POST", "/api/hosts/new-vps/install/retry", map[string]any{}, 202)
	if j = installationState(t, s, "completed"); j.Attempt != 2 {
		t.Fatal(j)
	}
	invoke(t, s, "POST", "/api/hosts/new-vps/install/retry", map[string]any{}, 202)
	if calls.Load() != 2 {
		t.Fatal("repeated completed install")
	}
	invoke(t, s, "POST", "/api/hosts/a/install", map[string]any{"command": "id"}, 400)
	invoke(t, s, "POST", "/api/hosts/missing/install", map[string]any{}, 404)
}
func TestAddWithoutInstallation(t *testing.T) {
	cfg, _ := fixture(t)
	cfg.Install = func(context.Context, inventory.Host, string, bootstrap.Emit) error {
		t.Error("unexpected installation")
		return nil
	}
	s := open(t, cfg)
	inv, _ := inventory.Read(cfg.Inventory)
	h := inv.Hosts[0]
	h.Name = "manual-vps"
	invoke(t, s, "POST", "/api/hosts", h, 201)
	if len(s.installs.List()) != 0 {
		t.Fatal("manual add created job")
	}
}

func TestRemoveAgentAndForgetHost(t *testing.T) {
	cfg, _ := fixture(t)
	h, err := inventory.Lookup(cfg.Inventory, "a")
	if err != nil {
		t.Fatal(err)
	}
	var uninstallCalls int
	cfg.Uninstall = func(_ context.Context, target inventory.Host) error {
		uninstallCalls++
		if target != h {
			t.Fatal("wrong SSH target")
		}
		if uninstallCalls == 1 {
			return &bootstrap.Failure{Code: "ssh_connection_failed"}
		}
		return nil
	}
	cfg.Install = func(context.Context, inventory.Host, string, bootstrap.Emit) error { return nil }
	s := open(t, cfg)
	other := h
	other.Address = "192.0.2.2"
	invoke(t, s, "POST", "/api/hosts/a/uninstall", other, 409)
	invoke(t, s, "POST", "/api/hosts/a/install", struct{}{}, 202)
	installationState(t, s, "completed")
	invoke(t, s, "POST", "/api/hosts/a/uninstall", h, 502)
	installationState(t, s, "completed")
	invoke(t, s, "POST", "/api/hosts/a/uninstall", h, 200)
	if saved, err := inventory.Lookup(cfg.Inventory, "a"); err != nil || saved != h || len(s.installs.List()) != 0 {
		t.Fatal("uninstall must preserve inventory and allow reinstall")
	}
	invoke(t, s, "POST", "/api/hosts/a/install", struct{}{}, 202)
	if j := installationState(t, s, "completed"); j.Attempt != 1 {
		t.Fatal(j)
	}
	invoke(t, s, "POST", "/api/hosts/a/remove", h, 200)
	if _, err := inventory.Lookup(cfg.Inventory, "a"); err == nil || uninstallCalls != 2 {
		t.Fatal("forget must only change local state")
	}
	s.Close()
	s = open(t, cfg)
	if len(s.installs.List()) != 0 {
		t.Fatal("removed job returned after restart")
	}
	invoke(t, s, "POST", "/api/hosts", other, 201)
}

func TestRemovalDuringInstall(t *testing.T) {
	cfg, _ := fixture(t)
	h, err := inventory.Lookup(cfg.Inventory, "a")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Install = func(ctx context.Context, _ inventory.Host, _ string, _ bootstrap.Emit) error {
		<-ctx.Done()
		return ctx.Err()
	}
	cfg.Uninstall = func(context.Context, inventory.Host) error { t.Fatal("unexpected SSH call"); return nil }
	s := open(t, cfg)
	invoke(t, s, "POST", "/api/hosts/a/install", struct{}{}, 202)
	invoke(t, s, "POST", "/api/hosts/a/remove", h, 409)
	invoke(t, s, "POST", "/api/hosts/a/uninstall", h, 409)
}

func TestReinstallAfterConfirmedAgentLoss(t *testing.T) {
	cfg, _ := fixture(t)
	var statusErr error
	cfg.Call = func(context.Context, inventory.Host, api.Request) (api.Response, error) {
		return api.Response{}, statusErr
	}
	var calls atomic.Int32
	cfg.Install = func(context.Context, inventory.Host, string, bootstrap.Emit) error {
		calls.Add(1)
		return nil
	}
	s := open(t, cfg)
	invoke(t, s, "POST", "/api/hosts/a/install", struct{}{}, 202)
	installationState(t, s, "completed")
	reinstall := map[string]bool{"reinstallMissing": true}
	statusErr = errors.New("connection failed")
	invoke(t, s, "POST", "/api/hosts/a/install", reinstall, 409)
	statusErr = transport.ErrAgentNotInstalled
	status := invoke(t, s, "GET", "/api/hosts/a/status", nil, 200)
	var result struct {
		ErrorCode string `json:"errorCode"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &result); err != nil || result.ErrorCode != "agent_not_installed" {
		t.Fatal(status.Body.String())
	}
	invoke(t, s, "POST", "/api/hosts/a/install", reinstall, 202)
	installationState(t, s, "completed")
	if calls.Load() != 2 {
		t.Fatalf("got %d installations", calls.Load())
	}
}
