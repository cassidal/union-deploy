// Package nepod supplies Docker plans to the durable executor.
package nepod

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"uniondeploy/internal/docker"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

type Runtime struct {
	stagingMu    sync.Mutex
	Limits       StagingLimits
	deliveryHook func(string) error
	restoreHook  func(string) error
	backupHook   func(string) error // private failure injection; never exposed over API

	Remote      *remote.Client
	Store       *store.Store
	Docker      docker.Engine
	Root, Owner string
	Secrets     secrets.Checker
}

func New(ctx context.Context, s *store.Store, engine docker.Engine, root string) (*Runtime, error) {
	owner, err := s.RuntimeOwner(ctx)
	if err != nil {
		return nil, err
	}
	return &Runtime{Store: s, Docker: engine, Root: root, Owner: owner, Secrets: secrets.Checker{Directory: filepath.Join(root, "secrets")}}, nil
}
func (r *Runtime) Registry() executor.Registry {
	return executor.Registry{
		executor.Key{Kind: spec.KindBackupRepository, Type: "apply"}:     r.repositoryPlan,
		executor.Key{Kind: spec.KindBackupRepository, Type: "reconcile"}: r.repositoryPlan,
		executor.Key{Kind: spec.KindBackupDestination, Type: "apply"}:    r.destinationPlan,
		executor.Key{Kind: spec.KindBackupDestination, Type: "deliver"}:  r.deliveryPlan,
		executor.Key{Kind: spec.KindNepod, Type: "restore"}:              r.restorePlan,
		executor.Key{Kind: spec.KindNepod, Type: "backup"}:               r.backupPlan,
		executor.Key{Kind: spec.KindNepod, Type: "apply"}:                r.Plan,
		executor.Key{Kind: spec.KindNepod, Type: "reconcile"}:            r.Plan,
	}
}
func (r *Runtime) Name(id string) string { return "union-" + r.Owner[:12] + "-" + id }

type desired struct {
	n          *spec.Nepod
	generation uint64
	hash       string
}

func decode(op state.Operation, doc json.RawMessage) (desired, error) {
	resource, err := spec.DecodeJSON(doc)
	if err != nil {
		return desired{}, err
	}
	n, ok := resource.(*spec.Nepod)
	if !ok {
		return desired{}, fmt.Errorf("not a nepod")
	}
	return desired{n: n, generation: op.Generation, hash: fmt.Sprintf("%x", sha256.Sum256(doc))}, nil
}

func (r *Runtime) Plan(op state.Operation, doc json.RawMessage) (executor.Plan, error) {
	d, err := decode(op, doc)
	if err != nil {
		return executor.Plan{}, err
	}
	names := []string{"prepare-data", "pull-image", "disable-old-restart", "stop-old-container", "remove-old-container", "create-container", "set-desired-state", "check-health", "restart-policy"}
	plan := executor.Plan{Version: "docker-nepod-v1"}
	for _, name := range names {
		plan.Steps = append(plan.Steps, executor.Step{Name: name, Timeout: time.Minute,
			Observe: func(ctx context.Context, _ executor.Input) (executor.Observation, error) {
				return r.observeStep(ctx, d, name)
			},
			Apply: func(ctx context.Context, _ executor.Input) error { return r.applyStep(ctx, d, name) },
		})
	}
	return plan, nil
}

func (r *Runtime) configuration(ctx context.Context, d desired) (client.ContainerCreateOptions, error) {
	n := d.n
	env := map[string]string{}
	for k, v := range n.Spec.Container.Environment {
		env[k] = v
	}
	for k, ref := range n.Spec.Container.Secrets {
		value, err := r.Secrets.Environment(ctx, ref)
		if err != nil {
			return client.ContainerCreateOptions{}, fault("secret_unavailable")
		}
		env[k] = value
	}
	entries := []string{}
	for k, v := range env {
		entries = append(entries, k+"="+v)
	}
	sort.Strings(entries)
	mounts := []mount.Mount{}
	for _, m := range n.Spec.Container.Mounts {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: r.dataPath(n.Metadata.ID, m.Data), Target: m.Target, BindOptions: &mount.BindOptions{CreateMountpoint: false}})
	}
	ports := network.PortMap{}
	exposed := network.PortSet{}
	for _, p := range n.Spec.Container.Ports {
		port, err := network.ParsePort(strconv.Itoa(int(p.ContainerPort)) + "/tcp")
		if err != nil {
			return client.ContainerCreateOptions{}, err
		}
		ports[port] = append(ports[port], network.PortBinding{HostIP: netip.MustParseAddr(p.HostIP), HostPort: strconv.Itoa(int(p.HostPort))})
		exposed[port] = struct{}{}
	}
	return client.ContainerCreateOptions{Name: r.Name(n.Metadata.ID), Config: &container.Config{Image: n.Spec.Container.Image, Env: entries, ExposedPorts: exposed, Labels: map[string]string{docker.OwnerLabel: r.Owner, docker.NepodLabel: n.Metadata.ID, docker.GenerationLabel: strconv.FormatUint(d.generation, 10), docker.SpecLabel: d.hash}, Healthcheck: &container.HealthConfig{Test: []string{"NONE"}}}, HostConfig: &container.HostConfig{Mounts: mounts, PortBindings: ports, RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled}, LogConfig: container.LogConfig{Type: "local", Config: map[string]string{"max-size": "10m", "max-file": "3"}}}}, nil
}

// owned checks both the deterministic name and the complete set of containers
// labelled for this owner/nepod. It never adopts or deletes a foreign object.
func (r *Runtime) owned(ctx context.Context, d desired) (*container.InspectResponse, error) {
	c, err := r.Docker.Inspect(ctx, r.Name(d.n.Metadata.ID))
	if err != nil {
		return nil, err
	}
	ids, err := r.Docker.List(ctx, r.Owner, d.n.Metadata.ID)
	if err != nil {
		return nil, err
	}
	if c == nil {
		if len(ids) != 0 {
			return nil, fault("container_name_conflict")
		}
		return nil, nil
	}
	if c.Config == nil || c.HostConfig == nil || c.State == nil || c.Config.Labels[docker.OwnerLabel] != r.Owner || c.Config.Labels[docker.NepodLabel] != d.n.Metadata.ID {
		return nil, fault("foreign_container")
	}
	if len(ids) != 1 || ids[0] != c.ID {
		return nil, fault("duplicate_container")
	}
	generation, err := strconv.ParseUint(c.Config.Labels[docker.GenerationLabel], 10, 64)
	if err != nil || generation == 0 || generation > d.generation {
		return nil, fault("container_generation_conflict")
	}
	if c.State.Paused || c.State.Dead || c.State.Status == "removing" {
		return nil, fault("container_state_conflict")
	}
	return c, nil
}
func (r *Runtime) current(ctx context.Context, d desired, c *container.InspectResponse) (bool, error) {
	if c == nil {
		return false, nil
	}
	desired, err := r.configuration(ctx, d)
	if err != nil {
		return false, err
	}
	if c.Config.Labels[docker.GenerationLabel] != strconv.FormatUint(d.generation, 10) || c.Config.Labels[docker.SpecLabel] != d.hash || c.Config.Image != desired.Config.Image {
		return false, nil
	}
	imageID, err := r.Docker.Image(ctx, d.n.Spec.Container.Image)
	if err != nil {
		return false, err
	}
	if imageID == "" || c.Image != imageID {
		return false, nil
	}
	if c.HostConfig.Privileged || c.HostConfig.NetworkMode.IsHost() || len(c.HostConfig.Binds) != 0 || !reflect.DeepEqual(c.HostConfig.PortBindings, desired.HostConfig.PortBindings) {
		return false, nil
	}
	if len(c.Mounts) != len(desired.HostConfig.Mounts) {
		return false, nil
	}
	for _, m := range desired.HostConfig.Mounts {
		found := false
		for _, actual := range c.Mounts {
			if actual.Type == mount.TypeBind && actual.Source == m.Source && actual.Destination == m.Target && actual.RW {
				found = true
			}
		}
		if !found {
			return false, nil
		}
	}
	actualEnv := map[string]string{}
	for _, item := range c.Config.Env {
		k, v, _ := strings.Cut(item, "=")
		actualEnv[k] = v
	}
	for _, item := range desired.Config.Env {
		k, v, _ := strings.Cut(item, "=")
		if actualEnv[k] != v {
			return false, nil
		}
	}
	return true, nil
}
func policy(d desired) container.RestartPolicy {
	if d.n.Spec.State == spec.StateSuspended {
		return container.RestartPolicy{Name: container.RestartPolicyDisabled}
	}
	return container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 3}
}
func truth(value bool) executor.Observation {
	if value {
		return executor.Satisfied
	}
	return executor.Absent
}
func (r *Runtime) observeStep(ctx context.Context, d desired, step string) (executor.Observation, error) {
	dataReady, err := r.checkData(ctx, d.n)
	if err != nil {
		return executor.Conflict, err
	}
	if step == "prepare-data" {
		return truth(dataReady), nil
	}
	if !dataReady {
		return executor.Conflict, fault("data_not_ready")
	}
	if step == "pull-image" {
		id, err := r.Docker.Image(ctx, d.n.Spec.Container.Image)
		return truth(id != ""), err
	}
	c, err := r.owned(ctx, d)
	if err != nil {
		return executor.Unknown, err
	}
	current, err := r.current(ctx, d, c)
	if err != nil {
		return executor.Unknown, err
	}
	switch step {
	case "disable-old-restart":
		return truth(c == nil || current || c.HostConfig.RestartPolicy.IsNone()), nil
	case "stop-old-container":
		if c == nil || current {
			return executor.Satisfied, nil
		}
		if c.State.Restarting {
			return executor.Unknown, nil
		}
		return truth(!c.State.Running), nil
	case "remove-old-container":
		return truth(c == nil || current), nil
	case "create-container":
		if c != nil && !current {
			return executor.Conflict, fault("container_config_conflict")
		}
		return truth(current), nil
	case "set-desired-state":
		if !current {
			return executor.Conflict, fault("container_config_conflict")
		}
		if c.State.Restarting {
			return executor.Unknown, nil
		}
		return truth(c.State.Running == (d.n.Spec.State == spec.StateRunning)), nil
	case "check-health":
		if !current {
			return executor.Conflict, fault("container_config_conflict")
		}
		if d.n.Spec.State == spec.StateSuspended {
			return truth(!c.State.Running), nil
		}
		if !c.State.Running || c.State.Restarting {
			return executor.Unknown, nil
		}
		if !r.healthy(ctx, d.n) {
			return executor.Unknown, nil
		}
		again, err := r.owned(ctx, d)
		if err != nil {
			return executor.Unknown, err
		}
		return truth(again != nil && again.ID == c.ID && again.State.Running && !again.State.Restarting), nil
	case "restart-policy":
		if !current {
			return executor.Conflict, fault("container_config_conflict")
		}
		p := policy(d)
		return truth(c.HostConfig.RestartPolicy.IsSame(&p)), nil
	}
	return executor.Unknown, fault("invalid_runtime_step")
}
func (r *Runtime) applyStep(ctx context.Context, d desired, step string) error {
	if step == "prepare-data" {
		return r.prepareData(ctx, d.n)
	}
	ready, err := r.checkData(ctx, d.n)
	if err != nil {
		return err
	}
	if !ready {
		return fault("data_not_ready")
	}
	if step == "pull-image" {
		return r.Docker.Pull(ctx, d.n.Spec.Container.Image)
	}
	c, err := r.owned(ctx, d)
	if err != nil {
		return err
	}
	current, err := r.current(ctx, d, c)
	if err != nil {
		return err
	}
	switch step {
	case "disable-old-restart":
		if c != nil && !current {
			return r.Docker.RestartPolicy(ctx, c.ID, container.RestartPolicy{Name: container.RestartPolicyDisabled})
		}
	case "stop-old-container":
		if c != nil && !current {
			if !c.HostConfig.RestartPolicy.IsNone() {
				return fault("restart_policy_conflict")
			}
			return r.Docker.Stop(ctx, c.ID)
		}
	case "remove-old-container":
		if c != nil && !current {
			if c.State.Running || c.State.Restarting || !c.HostConfig.RestartPolicy.IsNone() {
				return fault("container_not_stopped")
			}
			return r.Docker.Remove(ctx, c.ID)
		}
	case "create-container":
		if c == nil {
			config, err := r.configuration(ctx, d)
			if err != nil {
				return err
			}
			return r.Docker.Create(ctx, config)
		}
	case "set-desired-state":
		if !current {
			return fault("container_config_conflict")
		}
		if d.n.Spec.State == spec.StateRunning {
			return r.Docker.Start(ctx, c.ID)
		}
		return r.Docker.Stop(ctx, c.ID)
	case "restart-policy":
		if !current {
			return fault("container_config_conflict")
		}
		return r.Docker.RestartPolicy(ctx, c.ID, policy(d))
	case "check-health":
		return nil // Observe alone decides health; never restart on HTTP failure.
	}
	return nil
}
func (r *Runtime) healthy(ctx context.Context, n *spec.Nepod) bool {
	timeout, _ := time.ParseDuration(n.Spec.Container.Healthcheck.Timeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: timeout}).DialContext, DisableKeepAlives: true, TLSHandshakeTimeout: timeout}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, "GET", n.Spec.Container.Healthcheck.URL, nil)
	if err != nil {
		return false
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return false
	}
	response.Body.Close()
	return response.StatusCode == http.StatusOK
}
