package nepod

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"uniondeploy/internal/docker"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

// The fake models durable Docker effects, including a lost create response.
// Real daemon/HTTP/application behavior is covered by scripts/check-docker.py.
type fakeDocker struct {
	mu                              sync.Mutex
	c                               *container.InspectResponse
	image                           string
	creates, starts, stops, removes int
	lostCreate                      bool
}

func (f *fakeDocker) Inspect(context.Context, string) (*container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.c == nil {
		return nil, nil
	}
	raw, _ := json.Marshal(f.c)
	var c container.InspectResponse
	_ = json.Unmarshal(raw, &c)
	return &c, nil
}
func (f *fakeDocker) List(_ context.Context, owner, id string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.c != nil && f.c.Config.Labels[docker.OwnerLabel] == owner && f.c.Config.Labels[docker.NepodLabel] == id {
		return []string{f.c.ID}, nil
	}
	return nil, nil
}
func (f *fakeDocker) Image(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.image, nil
}
func (f *fakeDocker) Pull(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.image = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	return nil
}
func (f *fakeDocker) Create(_ context.Context, o client.ContainerCreateOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.c != nil {
		return errors.New("name conflict")
	}
	f.creates++
	f.c = &container.InspectResponse{ID: fmt.Sprintf("container-%d", f.creates), Config: o.Config, HostConfig: o.HostConfig, Image: f.image, State: &container.State{Status: "created"}}
	for _, m := range o.HostConfig.Mounts {
		f.c.Mounts = append(f.c.Mounts, container.MountPoint{Type: m.Type, Source: m.Source, Destination: m.Target, RW: true})
	}
	if f.lostCreate {
		return context.DeadlineExceeded
	}
	return nil
}
func (f *fakeDocker) RestartPolicy(_ context.Context, _ string, p container.RestartPolicy) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.c.HostConfig.RestartPolicy = p
	return nil
}
func (f *fakeDocker) Start(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	f.c.State = &container.State{Status: "running", Running: true}
	return nil
}
func (f *fakeDocker) Stop(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	f.c.State = &container.State{Status: "exited"}
	return nil
}
func (f *fakeDocker) Remove(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes++
	if f.c.State.Running {
		return errors.New("running")
	}
	f.c = nil
	return nil
}
func (*fakeDocker) Watch(ctx context.Context, _ string, _ chan<- struct{}) { <-ctx.Done() }
func (*fakeDocker) Close() error                                           { return nil }

func fixture(t *testing.T) (*Runtime, *fakeDocker, *spec.Nepod) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	f := &fakeDocker{}
	r, err := New(context.Background(), s, f, root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../../examples/vaultwarden-local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resource, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return r, f, resource.(*spec.Nepod)
}
func desiredFor(t *testing.T, n *spec.Nepod, g uint64) desired {
	t.Helper()
	b, _ := json.Marshal(n)
	d, e := decode(state.Operation{Generation: g}, b)
	if e != nil {
		t.Fatal(e)
	}
	return d
}
func requireFault(t *testing.T, err error, code string) {
	t.Helper()
	var f *executor.Fault
	if !errors.As(err, &f) || f.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}
func eventually(t *testing.T, check func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}
func runEngine(t *testing.T, r *Runtime) *executor.Engine {
	t.Helper()
	cfg := executor.Defaults()
	cfg.PollInterval = 5 * time.Millisecond
	cfg.Backoff = 5 * time.Millisecond
	cfg.MaxBackoff = 10 * time.Millisecond
	e, err := executor.New(r.Store, r.Registry(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.Stop()
		if err := e.Wait(); err != nil {
			t.Error(err)
		}
	})
	return e
}
func accept(t *testing.T, r *Runtime, n *spec.Nepod, key string, g uint64) state.Operation {
	t.Helper()
	b, _ := json.Marshal(n)
	op, err := r.Store.Accept(context.Background(), key, g, b)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func completed(t *testing.T, r *Runtime, op state.Operation) {
	t.Helper()
	eventually(t, func() bool {
		o, _ := r.Store.Operation(context.Background(), op.ID)
		return o.Status == state.Completed
	})
}

func TestDockerServiceWithoutVolumes(t *testing.T) {
	r, f, n := fixture(t)
	n.Spec.Profile = spec.DockerProfile
	n.Spec.Data = nil
	n.Spec.Container.Mounts = nil
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer server.Close()
	n.Spec.Container.Healthcheck.URL = server.URL + "/health"
	var port uint16
	fmt.Sscanf(strings.TrimPrefix(server.URL, "http://127.0.0.1:"), "%d", &port)
	n.Spec.Container.Ports[0].HostPort = port
	runEngine(t, r)
	completed(t, r, accept(t, r, n, "without-data", 0))
	c, err := f.Inspect(context.Background(), "")
	if err != nil || c == nil || !c.State.Running || len(c.Mounts) != 0 {
		t.Fatal("stateless service did not start", err)
	}
	if backupScope(n) {
		t.Fatal("no volumes to back up")
	}
}

func TestExecutorLostCreateAndReconcile(t *testing.T) {
	r, f, n := fixture(t)
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer server.Close()
	// Keep admission valid by using the actual probe port in the declaration.
	n.Spec.Container.Healthcheck.URL = server.URL + "/alive"
	var port uint16
	fmt.Sscanf(strings.TrimPrefix(server.URL, "http://127.0.0.1:"), "%d", &port)
	n.Spec.Container.Ports[0].HostPort = port
	f.lostCreate = true
	runEngine(t, r)
	op := accept(t, r, n, "initial", 0)
	completed(t, r, op)
	if f.creates != 1 {
		t.Fatal("duplicate create after lost response")
	}
	replay := accept(t, r, n, "initial", 0)
	if replay.ID != op.ID {
		t.Fatal("request not idempotent")
	}
	p := r.dataPath("vault", "vault-data")
	if err := os.WriteFile(filepath.Join(p, "fixture"), []byte("durable"), 0600); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.c = nil
	f.mu.Unlock()
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.creates == 2 && f.c.State.Running && f.c.HostConfig.RestartPolicy.MaximumRetryCount == 3
	})
	eventually(t, func() bool { m, _ := r.Store.Maintenance(ctx, op.Resource); return m == nil })
	b, err := os.ReadFile(filepath.Join(p, "fixture"))
	if err != nil || string(b) != "durable" {
		t.Fatal("data lost", err)
	}
	n.Spec.State = spec.StateSuspended
	completed(t, r, accept(t, r, n, "suspend", 1))
	c, _ := f.Inspect(ctx, "")
	if c.State.Running || !c.HostConfig.RestartPolicy.IsNone() {
		t.Fatal("suspend failed")
	}
	n.Spec.State = spec.StateRunning
	completed(t, r, accept(t, r, n, "resume", 2))
	c, _ = f.Inspect(ctx, "")
	if !c.State.Running {
		t.Fatal("resume failed")
	}
	if err := r.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	o, _ := r.Store.RuntimeObservation(ctx, "vault")
	if o.Health != "healthy" || o.Generation != 3 {
		t.Fatalf("observation %+v", o)
	}
}

func TestPersistentDataRefusesLossReplacementAndLayoutChange(t *testing.T) {
	for _, scenario := range []string{"missing", "replaced", "layout", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			r, _, n := fixture(t)
			ctx := context.Background()
			if err := r.prepareData(ctx, n); err != nil {
				t.Fatal(err)
			}
			path := r.dataPath("vault", "vault-data")
			if err := os.Rename(path, path+"-original"); err != nil {
				t.Fatal(err)
			}
			code := "data_missing_or_unsafe"
			switch scenario {
			case "replaced":
				os.Mkdir(path, 0700)
				code = "data_directory_replaced"
			case "layout":
				n.Spec.Container.Mounts[0].Target = "/other"
				code = "data_layout_changed"
			case "symlink":
				os.Symlink(path+"-original", path)
			}
			_, err := r.checkData(ctx, n)
			requireFault(t, err, code)
			if err := r.prepareData(ctx, n); err == nil {
				t.Fatal("unsafe data accepted")
			}
			if scenario == "missing" {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("empty vault recreated")
				}
			}
		})
	}
}
func TestUnclaimedExistingDataAndSymlinkParent(t *testing.T) {
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprint(link), func(t *testing.T) {
			r, _, n := fixture(t)
			p := r.dataPath("vault", "vault-data")
			if link {
				target := t.TempDir()
				os.Chmod(target, 0700)
				os.Symlink(target, filepath.Join(r.Root, "nepods", "vault"))
			} else {
				os.MkdirAll(p, 0700)
				os.WriteFile(filepath.Join(p, "existing"), []byte("data"), 0600)
			}
			if err := r.prepareData(context.Background(), n); err == nil {
				t.Fatal("claimed unsafe directory")
			}
		})
	}
}
func TestForeignContainerAndMissingDataBlockWithoutMutation(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			r, f, n := fixture(t)
			ctx := context.Background()
			if err := r.prepareData(ctx, n); err != nil {
				t.Fatal(err)
			}
			code := "foreign_container"
			if missing {
				os.Rename(r.dataPath("vault", "vault-data"), r.dataPath("vault", "vault-data")+"-old")
				code = "data_missing_or_unsafe"
			} else {
				f.c = &container.InspectResponse{ID: "foreign", Config: &container.Config{}, HostConfig: &container.HostConfig{}, State: &container.State{}}
			}
			runEngine(t, r)
			op := accept(t, r, n, "blocked", 0)
			eventually(t, func() bool { e, _ := r.Store.Execution(ctx, op.ID); return e.Phase == "blocked" })
			e, _ := r.Store.Execution(ctx, op.ID)
			if e.ErrorCode != code {
				t.Fatalf("%+v", e)
			}
			if f.creates+f.starts+f.stops+f.removes != 0 {
				t.Fatal("unsafe mutation")
			}
			m, _ := r.Store.Maintenance(ctx, op.Resource)
			if m == nil {
				t.Fatal("lost fence")
			}
		})
	}
}
func TestUnhealthyDoesNotRecreateAndSecretsStayOutOfJournal(t *testing.T) {
	r, f, n := fixture(t)
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	n.Spec.Container.Healthcheck.URL = server.URL + "/alive"
	var port uint16
	fmt.Sscanf(strings.TrimPrefix(server.URL, "http://127.0.0.1:"), "%d", &port)
	n.Spec.Container.Ports[0].HostPort = port
	n.Spec.Container.Secrets = map[string]string{"ADMIN_TOKEN": "token"}
	os.WriteFile(filepath.Join(r.Root, "secrets", "token"), []byte("private-test-value\n"), 0600)
	runEngine(t, r)
	op := accept(t, r, n, "unhealthy", 0)
	eventually(t, func() bool { e, _ := r.Store.Execution(ctx, op.ID); return e.Phase == "blocked" })
	d := desiredFor(t, n, 1)
	f.RestartPolicy(ctx, "", policy(d))
	o, repair := r.snapshot(ctx, d)
	if repair || o.Health != "unhealthy" {
		t.Fatalf("%+v repair %v", o, repair)
	}
	c, _ := f.Inspect(ctx, "")
	if f.creates != 1 || f.starts != 1 || f.removes != 0 {
		t.Fatal("unbounded restart")
	}
	_ = c
	steps, _ := r.Store.Steps(ctx, op.ID)
	raw, _ := json.Marshal(steps)
	if bytes.Contains(raw, []byte("private-test-value")) {
		t.Fatal("secret in journal")
	}
}

func TestManagedConfigurationDrift(t *testing.T) {
	for _, change := range []string{"image", "mount", "port", "environment", "privileged", "generation", "spec"} {
		t.Run(change, func(t *testing.T) {
			r, f, n := fixture(t)
			ctx := context.Background()
			d := desiredFor(t, n, 1)
			if err := r.prepareData(ctx, n); err != nil {
				t.Fatal(err)
			}
			f.Pull(ctx, n.Spec.Container.Image)
			options, err := r.configuration(ctx, d)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.Create(ctx, options); err != nil {
				t.Fatal(err)
			}
			c, _ := f.Inspect(ctx, "")
			if current, err := r.current(ctx, d, c); err != nil || !current {
				t.Fatal("initial config", err)
			}
			switch change {
			case "image":
				c.Image = "different-image"
			case "mount":
				c.Mounts[0].Source = "/different-data"
			case "port":
				c.HostConfig.PortBindings = nil
			case "environment":
				c.Config.Env = nil
			case "privileged":
				c.HostConfig.Privileged = true
			case "generation":
				c.Config.Labels[docker.GenerationLabel] = "2"
			case "spec":
				c.Config.Labels[docker.SpecLabel] = "different"
			}
			if current, err := r.current(ctx, d, c); err != nil || current {
				t.Fatal("drift ignored", err)
			}
		})
	}
}

func TestHealthDoesNotFollowRedirectOrProxy(t *testing.T) {
	r, _, n := fixture(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("followed redirect or proxy")
		w.WriteHeader(200)
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) { http.Redirect(w, q, target.URL, 302) }))
	defer server.Close()
	t.Setenv("HTTP_PROXY", target.URL)
	n.Spec.Container.Healthcheck.URL = server.URL
	if r.healthy(context.Background(), n) {
		t.Fatal("redirect considered healthy")
	}
}

func (f *fakeDocker) SaveImage(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("fixture image archive")), nil
}
func (f *fakeDocker) LoadImage(context.Context, io.Reader) error { return nil }

func TestMissingInitialBackupKeepsVolumeUninitialized(t *testing.T) {
	r, _, n := fixture(t)
	ctx := context.Background()
	n.Spec.InitialBackup = strings.Repeat("a", 64)
	accept(t, r, n, "seed", 0)
	requireFault(t, r.prepareData(ctx, n), "initial_backup_unavailable")
	if _, err := os.Stat(r.dataPath(n.Metadata.ID, n.Spec.Data[0].ID)); !os.IsNotExist(err) {
		t.Fatal("unexpected data volume", err)
	}
	n.Spec.InitialBackup = ""
	doc, err := json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Store.Accept(ctx, "drop-seed", 1, doc); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatal("changed initial backup", err)
	}
}
