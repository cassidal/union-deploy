// Package agent owns the API, durable queue, workers and child process lifetime.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"runtime"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/docker"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/hostinfo"
	"uniondeploy/internal/nepod"
	"uniondeploy/internal/process"
	"uniondeploy/internal/recovery"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/repository"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

type Config struct {
	StagingMaxBytes  int64
	StagingMaxCopies int
	StateDir         string
	ShutdownTimeout  time.Duration
	SocketPath       string
	Version          string
	Runtime          string
	DockerSocket     string
}

func Run(ctx context.Context, cfg Config, log *slog.Logger) error {
	return run(ctx, cfg, log, nil)
}

// The hook is private and used to exercise lifecycle ownership of real child
// processes in tests. Production does not accept commands or shell hooks.
func run(ctx context.Context, cfg Config, log *slog.Logger, ready func(*store.Store, *process.Manager) error) (err error) {
	if cfg.Runtime == "" {
		cfg.Runtime = "disabled"
		if runtime.GOOS == "linux" {
			cfg.Runtime = "docker"
		}
	}
	if cfg.Runtime != "docker" && cfg.Runtime != "disabled" {
		return errors.New("runtime must be docker or disabled")
	}
	if cfg.Runtime == "docker" && runtime.GOOS != "linux" {
		return errors.New("Docker runtime requires an agent on the Linux Docker host")
	}
	if cfg.DockerSocket == "" {
		cfg.DockerSocket = "/var/run/docker.sock"
	}
	if cfg.ShutdownTimeout < time.Second || cfg.ShutdownTimeout > time.Minute {
		return errors.New("shutdown timeout must be between 1s and 1m")
	}
	limits := nepod.DefaultStagingLimits()
	if cfg.StagingMaxBytes != 0 {
		limits.MaxBytes = cfg.StagingMaxBytes
	}
	if cfg.StagingMaxCopies != 0 {
		limits.MaxCopies = cfg.StagingMaxCopies
	}
	if err := limits.Validate(); err != nil {
		return err
	}
	log.Info("agent_starting")
	initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	s, err := store.Open(initCtx, cfg.StateDir)
	cancel()
	if err != nil {
		// Never log raw SQL errors or user configuration. A failing trigger or a
		// dependency could include secrets in its error text.
		log.Error("agent_start_failed", "code", failureCode(err))
		return err
	}
	children := process.New(500 * time.Millisecond)
	var server *api.Server
	var engine *executor.Engine
	var dockerClient *docker.Client
	var reconcile *nepod.Reconciler
	var automation *nepod.Reconciler
	defer func() {
		log.Info("agent_stopping")
		stopCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		var apiErr error
		if server != nil {
			apiErr = server.Shutdown(stopCtx)
		}
		if automation != nil {
			automation.Stop()
		}
		if engine != nil {
			engine.Stop()
		}
		if reconcile != nil {
			reconcile.Stop()
		}
		childErr := children.Shutdown(stopCtx)
		var executorErr error
		// Drivers must honor cancellation and reap their children. Never close
		// SQLite underneath a worker still recording an ambiguous effect.
		if engine != nil {
			executorErr = engine.Wait()
		}
		if reconcile != nil {
			executorErr = errors.Join(executorErr, reconcile.Wait())
		}
		if automation != nil {
			executorErr = errors.Join(executorErr, automation.Wait())
		}
		if dockerClient != nil {
			executorErr = errors.Join(executorErr, dockerClient.Close())
		}
		closeErr := s.Close()
		err = errors.Join(err, apiErr, childErr, executorErr, closeErr)
		if err != nil {
			log.Error("agent_stop_failed", "code", "shutdown_failed")
		} else {
			log.Info("agent_stopped")
		}
	}()
	stats, err := s.Stats(ctx)
	if err != nil {
		return err
	}
	socket := cfg.SocketPath
	if socket == "" {
		socket = api.SocketForState(cfg.StateDir)
	}
	checker := secrets.Checker{Directory: filepath.Join(cfg.StateDir, "secrets")}
	registry := executor.Registry{}
	var runtimeDriver *nepod.Runtime
	if cfg.Runtime == "docker" {
		dockerClient, err = docker.New(cfg.DockerSocket)
		if err != nil {
			return err
		}
		runtimeDriver, err = nepod.New(ctx, s, dockerClient, cfg.StateDir)
		if err != nil {
			return err
		}
		if err = remote.CleanupCredentials(cfg.StateDir); err != nil {
			return err
		}
		runtimeDriver.Remote = &remote.Client{Root: cfg.StateDir, Executable: "/usr/local/bin/restic", Secrets: checker, Runner: children}
		runtimeDriver.Limits = limits
		registry = runtimeDriver.Registry()
	}
	worker, err := executor.New(s, registry, executor.Defaults())
	if err != nil {
		return err
	}
	if err := worker.Start(ctx); err != nil {
		log.Error("agent_start_failed", "code", "recovery_failed")
		return err
	}
	engine = worker
	var reconcileDone <-chan struct{}
	var automationDone <-chan struct{}
	if runtimeDriver != nil {
		reconcile = runtimeDriver.StartReconcile(ctx, 15*time.Second)
		reconcileDone = reconcile.Done()
		automation = runtimeDriver.StartAutomation(ctx, 5*time.Second)
		automationDone = automation.Done()
	}
	handler := api.NewHandler(s, checker.Check, cfg.Version)
	handler.HostInfo = func() *hostinfo.Observation { return hostinfo.Observe(cfg.StateDir) }
	handler.ExportRecovery = func(ctx context.Context, id string, key []byte) (any, error) {
		return recovery.Export(ctx, s, checker, id, key)
	}
	handler.RepositorySpace = func(ctx context.Context, id string) *repository.Space {
		resource, err := s.Resource(ctx, state.ResourceRef{Kind: spec.KindBackupRepository, ID: id})
		if err != nil {
			return nil
		}
		doc, err := spec.DecodeJSON(resource.Document)
		if err != nil {
			return nil
		}
		return repository.ObserveSpace(ctx, filepath.Join(cfg.StateDir, "repositories", id, "data"), id, doc.(*spec.BackupRepository).Spec.QuotaBytes)
	}
	handler.ExecutorEnabled = true
	handler.RuntimeEnabled = runtimeDriver != nil
	handler.VaultImportEnabled = handler.RuntimeEnabled && cfg.StateDir == "/var/lib/union-agent"
	handler.SchedulerEnabled = runtimeDriver != nil
	server, err = api.Start(socket, handler)
	if err != nil {
		log.Error("agent_start_failed", "code", "socket_start_failed")
		return err
	}
	log.Info("agent_ready", "schema_version", stats.SchemaVersion, "resources", stats.Resources, "queued", stats.Queued, "interrupted", stats.Running, "schedules", stats.Schedules, "api_enabled", true, "executor_enabled", true, "runtime_enabled", runtimeDriver != nil, "scheduler_enabled", automation != nil)
	if ready != nil {
		if err := ready(s, children); err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
		return nil
	case <-automationDone:
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("automation stopped unexpectedly")
	case <-reconcileDone:
		if err := reconcile.Wait(); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("reconciler stopped unexpectedly")
	case <-engine.Done():
		if err := engine.Wait(); err != nil {
			log.Error("executor_failed", "code", "execution_failed")
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		return errors.New("executor stopped unexpectedly")
	case err := <-server.Done():
		if err != nil {
			return err
		}
		return errors.New("API server stopped unexpectedly")
	}
}

func failureCode(err error) string {
	switch {
	case errors.Is(err, store.ErrLocked):
		return "state_locked"
	case errors.Is(err, store.ErrUnsafePath):
		return "unsafe_state_path"
	case errors.Is(err, store.ErrMissingDatabase):
		return "state_missing"
	case errors.Is(err, store.ErrSchema):
		return "unsupported_schema"
	default:
		return "state_open_failed"
	}
}
