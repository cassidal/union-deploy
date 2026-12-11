// Package executor executes versioned plans with durable intent and observation.
// Drivers are trusted Go code, not remote scripts. Unsupported operations remain
// queued, explicitly waiting for a registered driver.
package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

type Observation int

// Fault is a safe machine-readable reason to retain the maintenance barrier.
// Drivers must use constant codes, never dependency error text or secret values.
type Fault struct{ Code string }

// SettledFailure proves compensation completed; maintenance can be released.
type SettledFailure struct{ Code string }

func (f *SettledFailure) Error() string { return f.Code }

func (f *Fault) Error() string { return f.Code }

const (
	Unknown Observation = iota
	Satisfied
	Absent
	Conflict
	// Recovering only permits compensation, never another attempt to copy data.
	Recovering
)

type Input struct {
	Operation state.Operation
	Document  json.RawMessage // immutable generation; never log this or driver errors
}

// Absent must prove both that the effect is absent AND that no previous attempt
// is still in flight. Otherwise Observe must return Unknown. Apply and Observe
// must respect context and return only after owned child processes are reaped.
type Step struct {
	Name    string
	Timeout time.Duration
	Observe func(context.Context, Input) (Observation, error)
	Apply   func(context.Context, Input) error
}
type Plan struct {
	Version string
	Steps   []Step
}
type Key struct {
	Kind spec.Kind
	Type string
}
type Builder func(state.Operation, json.RawMessage) (Plan, error)
type Registry map[Key]Builder

type Config struct {
	Parallelism  int
	MaxAttempts  int
	MaxChecks    int
	PollInterval time.Duration
	Backoff      time.Duration
	MaxBackoff   time.Duration
}

func Defaults() Config {
	return Config{Parallelism: 2, MaxAttempts: 3, MaxChecks: 6, PollInterval: 250 * time.Millisecond, Backoff: time.Second, MaxBackoff: 30 * time.Second}
}

type Engine struct {
	store    *store.Store
	registry Registry
	config   Config
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
	// Test-only failure injection; production CLI/API cannot set hooks.
	hook func(string, state.Operation)
}

func New(s *store.Store, registry Registry, cfg Config) (*Engine, error) {
	if cfg.Parallelism < 1 || cfg.Parallelism > 16 || cfg.MaxAttempts < 1 || cfg.MaxAttempts > 10 || cfg.MaxChecks < 1 || cfg.MaxChecks > 20 || cfg.PollInterval <= 0 || cfg.Backoff <= 0 || cfg.MaxBackoff < cfg.Backoff || cfg.MaxBackoff > time.Hour {
		return nil, errors.New("invalid executor limits")
	}
	copyRegistry := Registry{}
	for k, b := range registry {
		if b == nil {
			return nil, errors.New("nil plan builder")
		}
		copyRegistry[k] = b
	}
	return &Engine{store: s, registry: copyRegistry, config: cfg}, nil
}

// Start installs persisted maintenance fences before scheduling any work. A
// reconciler uses the same queue and durable resource lock.
func (e *Engine) Start(ctx context.Context) error {
	if e.done != nil {
		return errors.New("executor already started")
	}
	release, err := e.store.AcquireExecutor()
	if err != nil {
		return err
	}
	if err := e.store.PrepareRecovery(ctx); err != nil {
		release()
		return err
	}
	work, cancel := context.WithCancel(ctx)
	e.cancel = cancel
	e.done = make(chan struct{})
	go func() { defer close(e.done); defer release(); e.err = e.run(work) }()
	return nil
}
func (e *Engine) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
}
func (e *Engine) Done() <-chan struct{} { return e.done }
func (e *Engine) Wait() error           { <-e.done; return e.err }

func (e *Engine) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		id  string
		err error
	}
	results := make(chan result, e.config.Parallelism)
	active := map[string]bool{}
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	ticker := time.NewTicker(e.config.PollInterval)
	defer ticker.Stop()
	schedule := func() error {
		ops, err := e.store.Runnable(ctx, time.Now(), 200)
		if err != nil {
			return err
		}
		for _, op := range ops {
			if len(active) >= e.config.Parallelism {
				break
			}
			if active[op.ID] {
				continue
			}
			active[op.ID] = true
			workers.Add(1)
			go func() { defer workers.Done(); err := e.tick(ctx, op); results <- result{op.ID, err} }()
		}
		return nil
	}
	if err := schedule(); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-results:
			delete(active, r.id)
			if r.err != nil && !errors.Is(r.err, store.ErrOperationConflict) && ctx.Err() == nil {
				return errors.New("executor persistence or plan failure")
			}
		case <-ticker.C:
			if err := schedule(); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}

func planID(plan Plan) (string, error) {
	if spec.ValidateID(plan.Version) != nil || len(plan.Steps) == 0 || len(plan.Steps) > 32 {
		return "", errors.New("invalid execution plan")
	}
	signature := plan.Version
	names := map[string]bool{}
	for _, step := range plan.Steps {
		if spec.ValidateID(step.Name) != nil || names[step.Name] || step.Observe == nil || step.Apply == nil || step.Timeout <= 0 || step.Timeout > 5*time.Minute {
			return "", errors.New("invalid plan step")
		}
		names[step.Name] = true
		signature += fmt.Sprintf("\n%s:%d", step.Name, step.Timeout)
	}
	hash := sha256.Sum256([]byte(signature))
	return hex.EncodeToString(hash[:]), nil
}

func (e *Engine) point(name string, op state.Operation) {
	if e.hook != nil {
		e.hook(name, op)
	}
}

func (e *Engine) tick(ctx context.Context, op state.Operation) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	checkpoint, err := e.store.Execution(ctx, op.ID)
	if err != nil {
		return err
	}
	move := func(action store.ExecutionAction, plan, step, code string, next time.Time) error {
		var err error
		op, err = e.store.Move(ctx, op.ID, op.Revision, action, plan, step, code, next)
		return err
	}
	if op.Status == state.Queued {
		resource, err := e.store.Resource(ctx, op.Resource)
		if err != nil {
			return err
		}
		if op.Generation < resource.Generation {
			return move(store.Supersede, "", "superseded", "", time.Time{})
		}
	}
	builder, available := e.registry[Key{op.Resource.Kind, op.Type}]
	if !available {
		if op.Status == state.Running {
			return move(store.Block, "", "recovery-blocked", "driver_unavailable", time.Time{})
		}
		next := time.Now().Add(30 * time.Second)
		if checkpoint.Phase == "waiting_driver" {
			return e.store.DeferUnavailable(ctx, op.ID, op.Revision, next)
		}
		return move(store.WaitDriver, "", "waiting-driver", "driver_unavailable", next)
	}
	document, err := e.store.Generation(ctx, op.Resource, op.Generation)
	if err != nil {
		return err
	}
	plan, err := builder(op, document)
	if err != nil {
		return errors.New("cannot build execution plan")
	}
	fingerprint, err := planID(plan)
	if err != nil {
		return err
	}
	if op.Status == state.Queued {
		return move(store.Claim, fingerprint, "claimed", "", time.Time{})
	}
	if checkpoint.PlanID != fingerprint {
		return move(store.Block, "", "recovery-blocked", "plan_changed", time.Time{})
	}
	if checkpoint.StepIndex > len(plan.Steps) {
		return move(store.Block, "", "recovery-blocked", "invalid_checkpoint", time.Time{})
	}
	if checkpoint.StepIndex == len(plan.Steps) {
		return move(store.Finish, "", "completed", "", time.Time{})
	}
	step := plan.Steps[checkpoint.StepIndex]
	if checkpoint.Phase == "ready" {
		if err := move(store.Intent, "", step.Name, "", time.Time{}); err != nil {
			return err
		}
		e.point("after-intent", op)
	}
	input := Input{Operation: op, Document: document}
	observe := func() (Observation, error) {
		check, cancel := context.WithTimeout(ctx, step.Timeout)
		defer cancel()
		result, err := step.Observe(check, input)
		if check.Err() != nil {
			return Unknown, check.Err()
		}
		return result, err
	}
	observation, checkErr := observe()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if checkErr == nil && (observation == Recovering || (observation == Absent && checkpoint.Attempts < e.config.MaxAttempts)) {
		// Record the attempt BEFORE the effect. A crash at either side of this
		// boundary leaves verify, and restart always observes before another Apply.
		if err := move(store.Effect, "", step.Name, "", time.Time{}); err != nil {
			return err
		}
		checkpoint.Attempts++
		e.point("before-effect", op)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		action, cancel := context.WithTimeout(ctx, step.Timeout)
		_ = step.Apply(action, input) // success/error/timeout all require observation
		cancel()
		e.point("after-effect", op)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		observation, checkErr = observe()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if checkErr == nil && observation == Satisfied {
		e.point("before-result", op)
		if err := move(store.StepDone, "", step.Name, "", time.Time{}); err != nil {
			return err
		}
		e.point("after-result", op)
		return nil
	}
	var settled *SettledFailure
	if errors.As(checkErr, &settled) {
		return move(store.Fail, "", step.Name, settled.Code, time.Time{})
	}
	code := "observation_unknown"
	var fault *Fault
	if errors.As(checkErr, &fault) {
		return move(store.Block, "", step.Name, fault.Code, time.Time{})
	}
	if checkErr != nil {
		code = "observation_failed"
	} else if observation == Conflict {
		code = "effect_conflict"
	} else if observation == Absent {
		code = "effect_absent"
	}
	if observation == Conflict && checkErr == nil {
		return move(store.Block, "", step.Name, code, time.Time{})
	}
	if (observation == Absent && checkErr == nil && checkpoint.Attempts >= e.config.MaxAttempts) || (observation != Recovering && checkpoint.Checks+1 >= e.config.MaxChecks) {
		return move(store.Block, "", step.Name, "retry_exhausted", time.Time{})
	}
	delay := e.config.Backoff
	for i := 0; i < checkpoint.Checks && delay < e.config.MaxBackoff; i++ {
		delay *= 2
		if delay > e.config.MaxBackoff {
			delay = e.config.MaxBackoff
		}
	}
	return move(store.Retry, "", step.Name, code, time.Now().Add(delay))
}
