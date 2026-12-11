package nepod

import (
	"context"
	"errors"
	"sync"
	"time"

	"uniondeploy/internal/docker"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

type Reconciler struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func (r *Runtime) StartReconcile(parent context.Context, interval time.Duration) *Reconciler {
	ctx, cancel := context.WithCancel(parent)
	loop := &Reconciler{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(loop.done)
		wake := make(chan struct{}, 1)
		var events sync.WaitGroup
		events.Add(1)
		go func() { defer events.Done(); r.Docker.Watch(ctx, r.Owner, wake) }()
		defer func() { cancel(); events.Wait() }()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if err := r.ReconcileOnce(ctx); err != nil {
				if ctx.Err() == nil {
					loop.err = errors.New("reconcile persistence failure")
				}
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-wake:
				// Coalesce container events instead of restarting the scan per event.
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}
	}()
	return loop
}
func (l *Reconciler) Stop()                 { l.cancel() }
func (l *Reconciler) Done() <-chan struct{} { return l.done }
func (l *Reconciler) Wait() error           { <-l.done; return l.err }
func (r *Runtime) ReconcileOnce(ctx context.Context) error {
	after := state.ResourceRef{}
	for {
		page, more, err := r.Store.Summaries(ctx, 100, after)
		if err != nil {
			return err
		}
		for _, item := range page {
			if item.Ref.Kind == spec.KindBackupRepository {
				resource, err := r.Store.Resource(ctx, item.Ref)
				if err != nil {
					return err
				}
				if err = r.reconcileRepository(ctx, resource); err != nil {
					return err
				}
				continue
			}
			if item.Ref.Kind != spec.KindNepod {
				continue
			}
			resource, err := r.Store.Resource(ctx, item.Ref)
			if err != nil {
				return err
			}
			d, err := decode(state.Operation{Generation: resource.Generation}, resource.Document)
			if err != nil {
				return err
			}
			check, cancel := context.WithTimeout(ctx, 10*time.Second)
			observation, repair := r.snapshot(check, d)
			cancel()
			if repair && resource.AppliedGeneration == resource.Generation {
				_, err := r.Store.EnqueueReconcile(ctx, item.Ref.ID, resource.Generation, time.Now())
				if errors.Is(err, store.ErrRepairLimit) {
					observation.ErrorCode = "repair_limit"
				} else if err != nil {
					return err
				}
			}
			if err := r.Store.ObserveRuntime(ctx, item.Ref.ID, observation); err != nil {
				return err
			}
		}
		if !more {
			return nil
		}
		after = page[len(page)-1].Ref
	}
}
func (r *Runtime) snapshot(ctx context.Context, d desired) (observation store.RuntimeObservation, repair bool) {
	observation = store.RuntimeObservation{Generation: d.generation, State: "unknown", Health: "unknown", ObservedAt: time.Now().UTC()}
	fail := func(err error) (store.RuntimeObservation, bool) {
		var f *executor.Fault
		switch {
		case errors.As(err, &f):
			observation.ErrorCode = f.Code
		case errors.Is(err, docker.ErrIncompatible):
			observation.ErrorCode = "docker_api_incompatible"
		default:
			observation.ErrorCode = "docker_unavailable"
		}
		return observation, false
	}
	ready, err := r.checkData(ctx, d.n)
	if err != nil {
		return fail(err)
	}
	if !ready {
		observation.State = "pending"
		observation.ErrorCode = "data_not_ready"
		return observation, false
	}
	c, err := r.owned(ctx, d)
	if err != nil {
		return fail(err)
	}
	if c == nil {
		observation.State = "missing"
		return observation, true
	}
	observation.ContainerID = c.ID
	observation.State = string(c.State.Status)
	current, err := r.current(ctx, d, c)
	if err != nil {
		return fail(err)
	}
	if !current {
		observation.ErrorCode = "configuration_drift"
		return observation, true
	}
	if c.State.Restarting {
		observation.Health = "starting"
		return observation, false
	}
	desiredRunning := d.n.Spec.State == spec.StateRunning
	if c.State.Running != desiredRunning {
		observation.ErrorCode = "state_drift"
		return observation, true
	}
	if !desiredRunning {
		observation.Health = "not_checked"
	} else if r.healthy(ctx, d.n) {
		observation.Health = "healthy"
	} else {
		observation.Health = "unhealthy"
		observation.ErrorCode = "healthcheck_failed"
	}
	policy := policy(d)
	if !c.HostConfig.RestartPolicy.IsSame(&policy) {
		observation.ErrorCode = "restart_policy_drift"
		return observation, true
	}
	return observation, false
}
