package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func testStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func fixture(t *testing.T, id string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../examples/vaultwarden-local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	n := r.(*spec.Nepod)
	n.Metadata.ID = id
	b, err = json.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func accept(t *testing.T, s *store.Store, id string, generation uint64, doc []byte) state.Operation {
	t.Helper()
	op, err := s.Accept(context.Background(), id, generation, doc)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func config() Config {
	c := Defaults()
	c.PollInterval = 5 * time.Millisecond
	c.Backoff = 20 * time.Millisecond
	c.MaxBackoff = 40 * time.Millisecond
	return c
}
func registry(plan Plan) Registry {
	return Registry{Key{spec.KindNepod, "apply"}: func(state.Operation, json.RawMessage) (Plan, error) { return plan, nil }}
}
func start(t *testing.T, s *store.Store, plans Registry) *Engine {
	t.Helper()
	e, err := New(s, plans, config())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background()); err != nil {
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
func eventually(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition timed out")
}
func completed(t *testing.T, s *store.Store, id string) {
	t.Helper()
	eventually(t, func() bool { op, _ := s.Operation(context.Background(), id); return op.Status == state.Completed })
}

// The effect is a separately fsynced file, outside SQLite. The append-only call
// counter detects repeated Apply even when exclusive creation would hide it.
func filePlan(dir string) Plan {
	return Plan{Version: "file-v1", Steps: []Step{{Name: "write-marker", Timeout: time.Second,
		Observe: func(ctx context.Context, in Input) (Observation, error) {
			b, err := os.ReadFile(filepath.Join(dir, in.Operation.ID))
			if os.IsNotExist(err) {
				return Absent, nil
			}
			if err != nil {
				return Unknown, err
			}
			if string(b) != fmt.Sprint(in.Operation.Generation) {
				return Conflict, nil
			}
			return Satisfied, nil
		},
		Apply: func(ctx context.Context, in Input) error {
			log, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(log, in.Operation.ID)
			syncErr := log.Sync()
			log.Close()
			if err != nil {
				return err
			}
			if syncErr != nil {
				return syncErr
			}
			f, err := os.OpenFile(filepath.Join(dir, in.Operation.ID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(f, in.Operation.Generation)
			syncErr = f.Sync()
			f.Close()
			if err != nil {
				return err
			}
			if syncErr != nil {
				return syncErr
			}
			d, err := os.Open(dir)
			if err != nil {
				return err
			}
			defer d.Close()
			return d.Sync()
		}}}}
}

func TestCrashHelper(t *testing.T) {
	if os.Getenv("UNION_EXECUTOR_HELPER") != "1" {
		return
	}
	s, err := store.Open(context.Background(), os.Getenv("UNION_TEST_STATE"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(s, registry(filePlan(os.Getenv("UNION_TEST_EFFECTS"))), config())
	if err != nil {
		t.Fatal(err)
	}
	e.hook = func(point string, _ state.Operation) {
		if point == os.Getenv("UNION_TEST_POINT") {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-e.Done():
		t.Fatal(e.Wait())
	case <-time.After(5 * time.Second):
		t.Fatal("crash point not reached")
	}
}

func TestSIGKILLRecoveryAtActionBoundaries(t *testing.T) {
	for _, point := range []string{"after-intent", "before-effect", "after-effect", "before-result", "after-result"} {
		t.Run(point, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "state")
			effects := filepath.Join(root, "effects")
			if err := os.Mkdir(effects, 0700); err != nil {
				t.Fatal(err)
			}
			s := testStore(t, dir)
			op := accept(t, s, "create", 0, fixture(t, "vault"))
			s.Close()
			child := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$")
			child.Env = append(os.Environ(), "UNION_EXECUTOR_HELPER=1", "UNION_TEST_STATE="+dir, "UNION_TEST_EFFECTS="+effects, "UNION_TEST_POINT="+point)
			err := child.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("helper did not SIGKILL: %v", err)
			}
			s = testStore(t, dir)
			held, err := s.Maintenance(context.Background(), op.Resource)
			if err != nil || held == nil || held.OperationID != op.ID {
				t.Fatal("maintenance did not survive crash", err)
			}
			e := start(t, s, registry(filePlan(effects)))
			completed(t, s, op.ID)
			e.Stop()
			if err := e.Wait(); err != nil {
				t.Fatal(err)
			}
			calls, err := os.ReadFile(filepath.Join(effects, "calls"))
			if err != nil || strings.Count(string(calls), op.ID) != 1 {
				t.Fatalf("external action duplicated: %q %v", calls, err)
			}
			resource, _ := s.Resource(context.Background(), op.Resource)
			if resource.AppliedGeneration != 1 {
				t.Fatal("verified completion not applied")
			}
			held, err = s.Maintenance(context.Background(), op.Resource)
			if err != nil || held != nil {
				t.Fatal("completed operation retained maintenance")
			}
			steps, err := s.Steps(context.Background(), op.ID)
			if err != nil {
				t.Fatal(err)
			}
			seenIntent, seenEffect, seenResult := false, false, false
			for i, step := range steps {
				if step.Sequence != uint64(i+1) {
					t.Fatal("journal gap")
				}
				switch step.Phase {
				case "intent":
					seenIntent = true
				case "effect":
					if !seenIntent {
						t.Fatal("effect without durable intent")
					}
					seenEffect = true
				case "step-done":
					seenResult = true
				}
			}
			if !seenEffect || !seenResult {
				t.Fatal("missing action journal")
			}
		})
	}
}

func TestTimeoutAfterEffectObservesBeforeRetry(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "state"))
	op := accept(t, s, "create", 0, fixture(t, "vault"))
	var applied atomic.Bool
	var calls atomic.Int32
	plan := Plan{Version: "timeout-v1", Steps: []Step{{Name: "effect", Timeout: 20 * time.Millisecond,
		Observe: func(context.Context, Input) (Observation, error) {
			if applied.Load() {
				return Satisfied, nil
			}
			return Absent, nil
		},
		Apply: func(ctx context.Context, _ Input) error {
			calls.Add(1)
			applied.Store(true)
			<-ctx.Done()
			return ctx.Err()
		}}}}
	start(t, s, registry(plan))
	completed(t, s, op.ID)
	if calls.Load() != 1 {
		t.Fatal("timeout blindly replayed effect")
	}
}

func TestRetryBudgetAndAmbiguousMaintenanceSurviveRestart(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprint(unknown), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			s := testStore(t, dir)
			doc := fixture(t, "vault")
			op := accept(t, s, "create", 0, doc)
			var calls atomic.Int32
			plan := Plan{Version: "retry-v1", Steps: []Step{{Name: "effect", Timeout: time.Second,
				Observe: func(context.Context, Input) (Observation, error) {
					if unknown && calls.Load() > 0 {
						return Unknown, errors.New("private-driver-error")
					}
					return Absent, nil
				},
				Apply: func(context.Context, Input) error { calls.Add(1); return errors.New("private-driver-error") }}}}
			e := start(t, s, registry(plan))
			eventually(t, func() bool { x, _ := s.Execution(context.Background(), op.ID); return x.Phase == "retry" })
			checkpoint, _ := s.Execution(context.Background(), op.ID)
			if checkpoint.NextAttemptAt == nil || checkpoint.Checks == 0 {
				t.Fatal("retry not persisted")
			}
			e.Stop()
			e.Wait()
			s.Close()
			s = testStore(t, dir)
			e = start(t, s, registry(plan))
			eventually(t, func() bool { x, _ := s.Execution(context.Background(), op.ID); return x.Phase == "blocked" })
			want := int32(3)
			if unknown {
				want = 1
			}
			if calls.Load() != want {
				t.Fatalf("unsafe attempt count %d want %d", calls.Load(), want)
			}
			newer := accept(t, s, "newer", 1, doc)
			time.Sleep(40 * time.Millisecond)
			pending, _ := s.Operation(context.Background(), newer.ID)
			if pending.Status != state.Queued {
				t.Fatal("new generation bypassed maintenance")
			}
			view, err := s.OperationView(context.Background(), op.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(view)
			if bytes.Contains(raw, []byte("private-driver-error")) {
				t.Fatal("driver error leaked")
			}
			e.Stop()
			e.Wait()
			s.Close()
			s = testStore(t, dir)
			e = start(t, s, registry(plan))
			time.Sleep(40 * time.Millisecond)
			if calls.Load() != want {
				t.Fatal("restart reset retry budget")
			}
			m, _ := s.Maintenance(context.Background(), op.Resource)
			if m == nil {
				t.Fatal("ambiguous operation lost maintenance")
			}
		})
	}
}

func TestSupersessionAndUnavailableDriver(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "state"))
	doc := fixture(t, "vault")
	old := accept(t, s, "old", 0, doc)
	latest := accept(t, s, "latest", 1, doc)
	e := start(t, s, Registry{})
	eventually(t, func() bool {
		o, _ := s.Operation(context.Background(), old.ID)
		x, _ := s.Execution(context.Background(), latest.ID)
		return o.Status == state.Superseded && x.Phase == "waiting_driver"
	})
	op, _ := s.Operation(context.Background(), latest.ID)
	revision := op.Revision
	time.Sleep(30 * time.Millisecond)
	op, _ = s.Operation(context.Background(), latest.ID)
	if op.Status != state.Queued || op.Revision != revision {
		t.Fatal("unsupported work was completed or journal spammed")
	}
	resource, _ := s.Resource(context.Background(), op.Resource)
	if resource.AppliedGeneration != 0 {
		t.Fatal("fake deployment")
	}
	another, _ := New(s, Registry{}, config())
	if err := another.Start(context.Background()); !errors.Is(err, store.ErrLocked) {
		t.Fatalf("second executor accepted: %v", err)
	}
	e.Stop()
	e.Wait()
}

func TestParallelismAndImmutableRunningGeneration(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "state"))
	a := accept(t, s, "a1", 0, fixture(t, "a"))
	b := accept(t, s, "b1", 0, fixture(t, "b"))
	accept(t, s, "c1", 0, fixture(t, "c"))
	release := make(chan struct{})
	entered := make(chan string, 10)
	var active, peak atomic.Int32
	var mu sync.Mutex
	effects := map[string]bool{}
	documents := map[string]string{}
	plan := Plan{Version: "parallel-v1", Steps: []Step{{Name: "effect", Timeout: time.Second,
		Observe: func(_ context.Context, in Input) (Observation, error) {
			mu.Lock()
			defer mu.Unlock()
			if effects[in.Operation.ID] {
				return Satisfied, nil
			}
			return Absent, nil
		},
		Apply: func(ctx context.Context, in Input) error {
			n := active.Add(1)
			defer active.Add(-1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			entered <- in.Operation.ID
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			mu.Lock()
			effects[in.Operation.ID] = true
			documents[in.Operation.ID] = string(in.Document)
			mu.Unlock()
			return nil
		}}}}
	start(t, s, registry(plan))
	<-entered
	<-entered
	changed := bytes.Replace(fixture(t, "a"), []byte(`"state":"running"`), []byte(`"state":"suspended"`), 1)
	a2 := accept(t, s, "a2", 1, changed)
	time.Sleep(30 * time.Millisecond)
	pending, _ := s.Operation(context.Background(), a2.ID)
	if pending.Status != state.Queued {
		t.Fatal("same resource ran concurrently")
	}
	close(release)
	completed(t, s, a.ID)
	completed(t, s, b.ID)
	completed(t, s, a2.ID)
	if peak.Load() != 2 {
		t.Fatalf("parallelism %d", peak.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(documents[a.ID], `"state":"running"`) || !strings.Contains(documents[a2.ID], `"state":"suspended"`) {
		t.Fatal("running operation read latest instead of immutable generation")
	}
}

func TestChangedPlanDoesNotReplayInterruptedEffect(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "state"))
	op := accept(t, s, "create", 0, fixture(t, "vault"))
	effects := t.TempDir()
	plan := filePlan(effects)
	hash, _ := planID(plan)
	claimed, err := s.Move(context.Background(), op.ID, 0, store.Claim, hash, "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Move(context.Background(), op.ID, claimed.Revision, store.Intent, "", "write-marker", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	plan.Version = "file-v2"
	start(t, s, registry(plan))
	eventually(t, func() bool {
		x, _ := s.Execution(context.Background(), op.ID)
		return x.Phase == "blocked" && x.ErrorCode == "plan_changed"
	})
	if _, err := os.Stat(filepath.Join(effects, "calls")); !os.IsNotExist(err) {
		t.Fatal("changed plan executed")
	}
}

func TestRecoveryResumesNextStepAndRetainsVerifiedEffects(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	s := testStore(t, dir)
	op := accept(t, s, "create", 0, fixture(t, "vault"))
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	os.Mkdir(first, 0700)
	os.Mkdir(second, 0700)
	plan := filePlan(first)
	plan.Version = "two-step-v1"
	plan.Steps[0].Name = "first-effect"
	step := filePlan(second).Steps[0]
	step.Name = "second-effect"
	plan.Steps = append(plan.Steps, step)
	e, err := New(s, registry(plan), config())
	if err != nil {
		t.Fatal(err)
	}
	e.hook = func(point string, _ state.Operation) {
		if point == "after-result" {
			e.Stop()
		}
	}
	if err := e.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.Wait(); err != nil {
		t.Fatal(err)
	}
	checkpoint, _ := s.Execution(context.Background(), op.ID)
	if checkpoint.StepIndex != 1 {
		t.Fatal("verified step checkpoint lost")
	}
	s.Close()
	s = testStore(t, dir)
	start(t, s, registry(plan))
	completed(t, s, op.ID)
	for _, path := range []string{first, second} {
		calls, err := os.ReadFile(filepath.Join(path, "calls"))
		if err != nil || strings.Count(string(calls), op.ID) != 1 {
			t.Fatal("step replayed or skipped", err)
		}
	}
}
