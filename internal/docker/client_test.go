package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func testDocker(t *testing.T, version string, endpoint http.HandlerFunc) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "docker-api-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.56")
			w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/version"):
			w.Write([]byte(version))
		default:
			endpoint(w, r)
		}
	})
	server := &http.Server{Handler: h}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	c, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

const engineVersion = `{"Os":"linux","ApiVersion":"1.56","MinAPIVersion":"1.44","Components":[{"Name":"Engine"}]}`

func TestNegotiationFiltersRemovalAndSafeErrors(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://invalid.example:2375")
	t.Setenv("DOCKER_API_VERSION", "1.20")
	c := testDocker(t, engineVersion, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1.56/") {
			t.Errorf("negotiation: %s", r.URL.Path)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			if r.URL.Query().Get("all") != "1" {
				t.Error("stopped containers omitted")
			}
			var filters client.Filters
			if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil || len(filters["label"]) != 2 {
				t.Error("missing label filters")
			}
			json.NewEncoder(w).Encode([]any{map[string]any{"Id": "owned", "Labels": map[string]string{OwnerLabel: "owner", NepodLabel: "vault"}}, map[string]any{"Id": "foreign", "Labels": map[string]string{OwnerLabel: "owner", NepodLabel: "other"}}})
		case r.Method == "DELETE":
			if r.URL.Query().Get("force") == "1" || r.URL.Query().Get("v") == "1" {
				t.Error("unsafe remove")
			}
			w.WriteHeader(204)
		case strings.HasSuffix(r.URL.Path, "/containers/missing/json"):
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"not found"}`))
		default:
			w.WriteHeader(500)
			w.Write([]byte(`{"message":"DO_NOT_LEAK_SECRET"}`))
		}
	})
	ids, err := c.List(context.Background(), "owner", "vault")
	if err != nil || len(ids) != 1 || ids[0] != "owned" {
		t.Fatalf("%v %v", ids, err)
	}
	if err = c.Remove(context.Background(), "owned"); err != nil {
		t.Fatal(err)
	}
	if item, err := c.Inspect(context.Background(), "missing"); item != nil || err != nil {
		t.Fatal("missing inspect", err)
	}
	if err = c.Create(context.Background(), client.ContainerCreateOptions{Config: &container.Config{Image: "fixture", Env: []string{"TOKEN=secret"}}}); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "SECRET") {
		t.Fatal("unsafe error", err)
	}
}
func TestCompatibilityRefusesBeforeRuntimeRequests(t *testing.T) {
	for _, v := range []string{`{"Os":"linux","ApiVersion":"1.43"}`, `{"Os":"windows","ApiVersion":"1.56"}`, `{"Os":"linux","ApiVersion":"1.57","MinAPIVersion":"1.57"}`, `{"Os":"linux","ApiVersion":"1.56","Components":[{"Name":"Podman Engine"}]}`} {
		t.Run(v, func(t *testing.T) {
			c := testDocker(t, v, func(w http.ResponseWriter, r *http.Request) { t.Error("runtime request to incompatible engine") })
			if _, err := c.Inspect(context.Background(), "x"); !errors.Is(err, ErrIncompatible) {
				t.Fatal(err)
			}
		})
	}
	for _, p := range []string{"relative", "tcp://host:2375", "/run/../socket"} {
		if c, err := New(p); err == nil {
			c.Close()
			t.Fatalf("accepted %s", p)
		}
	}
}
func TestWatchCancellationAndUnavailableDaemon(t *testing.T) {
	c, err := New("/private/tmp/union-deploy-no-daemon.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.Watch(ctx, "owner", make(chan struct{}, 1)) }()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watch ignores cancellation")
	}
	if _, err := c.Image(context.Background(), "fixture"); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestRestoreProbeUsesFixedBoundedExec(t *testing.T) {
	calls := 0
	c := testDocker(t, engineVersion, func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/candidate/exec"):
			var v container.ExecCreateRequest
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
				t.Error(err)
			}
			if v.Privileged || v.AttachStdout || v.AttachStderr || v.AttachStdin || v.Tty || strings.Join(v.Cmd, " ") != "curl --noproxy * --fail --silent --max-time 3 --output /dev/null http://127.0.0.1:80/alive" {
				t.Error("unsafe restore probe", v.Cmd)
			}
			w.Write([]byte(`{"Id":"probe"}`))
		case strings.HasSuffix(r.URL.Path, "/exec/probe/start"):
			var v container.ExecStartRequest
			json.NewDecoder(r.Body).Decode(&v)
			if !v.Detach {
				t.Error("probe not detached")
			}
			w.WriteHeader(200)
		case strings.HasSuffix(r.URL.Path, "/exec/probe/json"):
			w.Write([]byte(`{"ID":"probe","Running":false,"ExitCode":0}`))
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	})
	ok, err := c.ProbeVault(context.Background(), "candidate")
	if !ok || err != nil || calls != 3 {
		t.Fatal(ok, err, calls)
	}
}
