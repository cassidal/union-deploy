package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/process"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/store"
)

func TestLifecycleLockAndChildShutdown(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socketDir, err := os.MkdirTemp("/tmp", "union-agent-sock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	socket := filepath.Join(socketDir, "agent.sock")
	pidfile := filepath.Join(t.TempDir(), "child")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	childDone := make(chan error, 1)
	var logs bytes.Buffer
	go func() {
		done <- run(ctx, Config{Runtime: "disabled", StateDir: dir, ShutdownTimeout: 3 * time.Second, SocketPath: socket}, slog.New(slog.NewJSONHandler(&logs, nil)), func(_ *store.Store, m *process.Manager) error {
			go func() {
				_, err := m.Run(context.Background(), "/bin/sh", []string{"-c", `printf '%s' "$$" > "$1"; exec sleep 30`, "helper", pidfile})
				childDone <- err
			}()
			close(ready)
			return nil
		})
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("service failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup timeout")
	}
	if _, err := store.Open(context.Background(), dir); !errors.Is(err, store.ErrLocked) {
		t.Fatalf("second owner: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(pidfile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child startup timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown timeout")
	}
	select {
	case err := <-childDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("child run did not return after shutdown")
	}
	reopened, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal("lock was not released", err)
	}
	reopened.Close()
	if !strings.Contains(logs.String(), `"msg":"agent_ready"`) || !strings.Contains(logs.String(), `"msg":"agent_stopped"`) {
		t.Fatal("missing structured lifecycle logs")
	}
}

func TestServiceRunsQueueAndExposesJournal(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "union-queue-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	socket := filepath.Join(dir, "agent.sock")
	go func() {
		done <- run(ctx, Config{Runtime: "disabled", StateDir: filepath.Join(dir, "state"), SocketPath: socket, ShutdownTimeout: time.Second}, slog.New(slog.NewJSONHandler(io.Discard, nil)), func(*store.Store, *process.Manager) error { close(ready); return nil })
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup timeout")
	}
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	capabilities, err := api.Call(ctx, socket, api.Request{APIVersion: api.Version, Method: api.Capabilities})
	if err != nil {
		t.Fatal(err)
	}
	var caps struct {
		ExecutorEnabled bool
		RuntimeEnabled  bool
	}
	if err := json.Unmarshal(capabilities.Result, &caps); err != nil || !caps.ExecutorEnabled || caps.RuntimeEnabled {
		t.Fatal("incorrect capabilities", err)
	}
	b, err := os.ReadFile("../../examples/vaultwarden-local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resource, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	document, _ := json.Marshal(resource)
	zero := uint64(0)
	response, err := api.Call(ctx, socket, api.Request{APIVersion: api.Version, Method: api.Apply, RequestID: "create", ExpectedGeneration: &zero, Resource: document})
	if err != nil || response.Error != nil {
		t.Fatal("apply", err, response.Error)
	}
	var accepted api.Accepted
	json.Unmarshal(response.Result, &accepted)
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := api.Call(ctx, socket, api.Request{APIVersion: api.Version, Method: api.OperationGet, OperationID: accepted.OperationID})
		if err != nil {
			t.Fatal(err)
		}
		var view store.OperationView
		if err := json.Unmarshal(response.Result, &view); err != nil {
			t.Fatal(err)
		}
		if view.Execution != nil && view.Execution.Phase == "waiting_driver" {
			if len(view.Steps) != 1 || view.Steps[0].Phase != "waiting-driver" || view.Status != "queued" {
				t.Fatal("journal or status incorrect")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("service did not process durable queue")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartupFailureDoesNotLeakDatabaseContents(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.db"), []byte("private-value-not-for-logs"), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	err := Run(context.Background(), Config{Runtime: "disabled", StateDir: dir, ShutdownTimeout: time.Second}, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err == nil {
		t.Fatal("corrupt database was accepted")
	}
	if strings.Contains(logs.String(), "private-value-not-for-logs") || strings.Contains(logs.String(), "agent_ready") {
		t.Fatal("unsafe startup logging")
	}
	if err := Run(context.Background(), Config{Runtime: "disabled", StateDir: dir}, slog.New(slog.NewJSONHandler(io.Discard, nil))); err == nil {
		t.Fatal("unbounded shutdown accepted")
	}
}
