package nepod

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sys/unix"
	"uniondeploy/internal/docker"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/repository"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

const repositoryLabel = "io.uniondeploy.repository"

type repositoryDesired struct {
	n          *spec.BackupRepository
	generation uint64
	hash       string
}

func decodeRepository(op state.Operation, raw json.RawMessage) (repositoryDesired, error) {
	v, err := spec.DecodeJSON(raw)
	if err != nil {
		return repositoryDesired{}, err
	}
	n, ok := v.(*spec.BackupRepository)
	if !ok {
		return repositoryDesired{}, errors.New("not a repository")
	}
	return repositoryDesired{n, op.Generation, fmt.Sprintf("%x", sha256.Sum256(raw))}, nil
}
func (r *Runtime) repositoryPath(id string) string { return filepath.Join(r.Root, "repositories", id) }
func (r *Runtime) repositoryConfigPath(d repositoryDesired) string {
	return filepath.Join(r.repositoryPath(d.n.Metadata.ID), "config", strconv.FormatUint(d.generation, 10))
}
func (r *Runtime) repositoryName(id string) string {
	return "union-repository-" + r.Owner[:12] + "-" + id
}
func (r *Runtime) repositoryPlan(op state.Operation, raw json.RawMessage) (executor.Plan, error) {
	d, err := decodeRepository(op, raw)
	if err != nil {
		return executor.Plan{}, err
	}
	plan := executor.Plan{Version: "rest-server-v1"}
	for _, step := range []string{"prepare-repository", "pull-repository-image", "stop-repository", "remove-repository", "create-repository", "start-repository", "check-repository"} {
		plan.Steps = append(plan.Steps, executor.Step{Name: step, Timeout: time.Minute, Observe: func(ctx context.Context, _ executor.Input) (executor.Observation, error) {
			return r.observeRepository(ctx, d, step)
		}, Apply: func(ctx context.Context, _ executor.Input) error { return r.applyRepository(ctx, d, step) }})
	}
	return plan, nil
}
func (r *Runtime) repositoryDataReady(ctx context.Context, d repositoryDesired) (bool, error) {
	saved, err := r.Store.RepositoryData(ctx, d.n.Metadata.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !saved.Ready {
		return false, nil
	}
	base := r.repositoryPath(d.n.Metadata.ID)
	for _, p := range []string{filepath.Join(r.Root, "repositories"), base, filepath.Join(base, "data")} {
		if privatefs.CheckPath(p, true) != nil {
			return false, fault("repository_data_missing")
		}
	}
	var st unix.Stat_t
	if unix.Lstat(filepath.Join(base, "data"), &st) != nil || uint64(st.Dev) != saved.Device || uint64(st.Ino) != saved.Inode {
		return false, fault("repository_data_replaced")
	}
	return true, nil
}
func (r *Runtime) repositoryMaterialReady(d repositoryDesired) bool {
	dir := r.repositoryConfigPath(d)
	if privatefs.CheckPath(filepath.Dir(dir), true) != nil || privatefs.CheckPath(dir, true) != nil {
		return false
	}
	if privatefs.CheckPath(filepath.Join(dir, "ready"), false) != nil {
		return false
	}
	marker, err := os.ReadFile(filepath.Join(dir, "ready"))
	if err != nil || string(marker) != d.hash {
		return false
	}
	for _, name := range []string{"cert", "key", "auth", "agent"} {
		if privatefs.CheckPath(filepath.Join(dir, name), false) != nil {
			return false
		}
	}
	return true
}
func (r *Runtime) prepareRepository(ctx context.Context, d repositoryDesired) error {
	if err := r.Store.ReserveRepository(ctx, d.n.Metadata.ID); err != nil {
		return err
	}
	ready, err := r.repositoryDataReady(ctx, d)
	if err != nil {
		return err
	}
	base := r.repositoryPath(d.n.Metadata.ID)
	if privatefs.CheckPath(filepath.Join(r.Root, "repositories"), true) != nil {
		return fault("repository_data_missing")
	}
	for _, p := range []string{base, filepath.Join(base, "data"), filepath.Join(base, "config"), r.repositoryConfigPath(d)} {
		if err = privatefs.Directory(p); err != nil {
			return err
		}
		if err = privatefs.SyncDir(p); err != nil {
			return err
		}
		if err = privatefs.SyncDir(filepath.Dir(p)); err != nil {
			return err
		}
	}
	if !ready {
		entries, err := os.ReadDir(filepath.Join(base, "data"))
		if err != nil {
			return err
		}
		if len(entries) != 0 {
			return fault("repository_unclaimed_data")
		}
		var st unix.Stat_t
		if err = unix.Lstat(filepath.Join(base, "data"), &st); err != nil {
			return err
		}
		if err = r.Store.MarkRepositoryReady(ctx, d.n.Metadata.ID, uint64(st.Dev), uint64(st.Ino)); err != nil {
			return err
		}
	}
	if r.repositoryMaterialReady(d) {
		return nil
	}
	values := map[string]string{}
	for name, ref := range map[string]string{"cert": d.n.Spec.TLSCertSecret, "key": d.n.Spec.TLSKeySecret, "auth": d.n.Spec.HTPasswdSecret} {
		v, err := r.Secrets.Environment(ctx, ref)
		if err != nil {
			return fault("secret_unavailable")
		}
		values[name] = v
	}
	pair, err := tls.X509KeyPair([]byte(values["cert"]), []byte(values["key"]))
	if err != nil || len(pair.Certificate) == 0 {
		return fault("repository_tls_invalid")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || time.Now().Before(leaf.NotBefore) || time.Now().After(leaf.NotAfter) {
		return fault("repository_tls_invalid")
	}
	for _, line := range strings.Split(values["auth"], "\n") {
		username, hash, ok := strings.Cut(line, ":")
		if !ok || spec.ValidateID(username) != nil {
			return fault("repository_auth_invalid")
		}
		if _, err = bcrypt.Cost([]byte(hash)); err != nil {
			return fault("repository_auth_invalid")
		}
	}
	dir := r.repositoryConfigPath(d)
	// Incomplete material is not mounted by any container. Atomic replacements
	// make retries safe without mutating the previous generation's TLS/auth files.
	for name, value := range values {
		if err = writeMaterial(filepath.Join(dir, name), []byte(value+"\n"), 0600); err != nil {
			return err
		}
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		executable = "/proc/self/exe"
	}
	f, err := os.Open(executable)
	if err != nil {
		return err
	}
	binary, err := io.ReadAll(io.LimitReader(f, 128<<20))
	f.Close()
	if err != nil || len(binary) == 128<<20 {
		return fault("repository_runtime_unavailable")
	}
	if err = writeMaterial(filepath.Join(dir, "agent"), binary, 0500); err != nil {
		return err
	}
	return writeMaterial(filepath.Join(dir, "ready"), []byte(d.hash), 0600)
}
func writeMaterial(path string, data []byte, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".material-")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if err = file.Chmod(mode); err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	return privatefs.SyncDir(filepath.Dir(path))
}
func (r *Runtime) repositoryConfiguration(d repositoryDesired) client.ContainerCreateOptions {
	addr := netip.MustParseAddrPort(d.n.Spec.Listen)
	port, _ := network.ParsePort("8443/tcp")
	config := r.repositoryConfigPath(d)
	return client.ContainerCreateOptions{Name: r.repositoryName(d.n.Metadata.ID), Config: &container.Config{
		Image: repository.Image, ExposedPorts: network.PortSet{port: struct{}{}}, Entrypoint: []string{"/union-agent"}, Cmd: []string{"repository-server", "--id", d.n.Metadata.ID, "--quota", strconv.FormatInt(d.n.Spec.QuotaBytes, 10)},
		Labels: map[string]string{docker.OwnerLabel: r.Owner, repositoryLabel: d.n.Metadata.ID, docker.GenerationLabel: strconv.FormatUint(d.generation, 10), docker.SpecLabel: d.hash}, Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}, HostConfig: &container.HostConfig{RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 3}, ReadonlyRootfs: true, SecurityOpt: []string{"no-new-privileges:true"},
		PortBindings: network.PortMap{port: []network.PortBinding{{HostIP: addr.Addr(), HostPort: strconv.Itoa(int(addr.Port()))}}},
		Mounts: []mount.Mount{{Type: mount.TypeBind, Source: filepath.Join(r.repositoryPath(d.n.Metadata.ID), "data"), Target: "/data", BindOptions: &mount.BindOptions{CreateMountpoint: false}},
			{Type: mount.TypeBind, Source: config, Target: "/config", ReadOnly: true, BindOptions: &mount.BindOptions{CreateMountpoint: false}},
			{Type: mount.TypeBind, Source: filepath.Join(config, "agent"), Target: "/union-agent", ReadOnly: true, BindOptions: &mount.BindOptions{CreateMountpoint: false}}},
		LogConfig: container.LogConfig{Type: "none"},
	}}
}
func (r *Runtime) ownedRepository(ctx context.Context, d repositoryDesired) (*container.InspectResponse, error) {
	c, err := r.Docker.Inspect(ctx, r.repositoryName(d.n.Metadata.ID))
	if err != nil || c == nil {
		return c, err
	}
	if c.Config == nil || c.HostConfig == nil || c.State == nil || c.Config.Labels[docker.OwnerLabel] != r.Owner || c.Config.Labels[repositoryLabel] != d.n.Metadata.ID || c.Config.Labels[docker.NepodLabel] != "" {
		return nil, fault("repository_foreign_container")
	}
	g, err := strconv.ParseUint(c.Config.Labels[docker.GenerationLabel], 10, 64)
	if err != nil || g == 0 || g > d.generation || c.State.Paused || c.State.Dead || c.State.Status == "removing" {
		return nil, fault("repository_container_conflict")
	}
	return c, nil
}
func (r *Runtime) currentRepository(ctx context.Context, d repositoryDesired, c *container.InspectResponse) (bool, error) {
	if c == nil {
		return false, nil
	}
	want := r.repositoryConfiguration(d)
	if c.Config.Labels[docker.SpecLabel] != d.hash || c.Config.Labels[docker.GenerationLabel] != strconv.FormatUint(d.generation, 10) || c.Config.Image != repository.Image || !reflect.DeepEqual(c.Config.Entrypoint, want.Config.Entrypoint) || !reflect.DeepEqual(c.Config.Cmd, want.Config.Cmd) || c.HostConfig.Privileged || c.HostConfig.NetworkMode.IsHost() || len(c.HostConfig.Binds) != 0 || !c.HostConfig.ReadonlyRootfs || !reflect.DeepEqual(c.HostConfig.PortBindings, want.HostConfig.PortBindings) || len(c.Mounts) != len(want.HostConfig.Mounts) {
		return false, nil
	}
	for _, m := range want.HostConfig.Mounts {
		found := false
		for _, actual := range c.Mounts {
			if actual.Source == m.Source && actual.Destination == m.Target && actual.Type == m.Type && actual.RW != m.ReadOnly {
				found = true
			}
		}
		if !found {
			return false, nil
		}
	}
	image, err := r.Docker.Image(ctx, repository.Image)
	return image != "" && c.Image == image, err
}
func (r *Runtime) repositoryHealthy(ctx context.Context, d repositoryDesired) bool {
	cert, err := os.ReadFile(filepath.Join(r.repositoryConfigPath(d), "cert"))
	if err != nil {
		return false
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(cert) {
		return false
	}
	// Probe the published socket while verifying the pinned leaf and hostname
	// from its own SAN. It is not a remote client's CA policy.
	block, err := tls.LoadX509KeyPair(filepath.Join(r.repositoryConfigPath(d), "cert"), filepath.Join(r.repositoryConfigPath(d), "key"))
	if err != nil {
		return false
	}
	leaf, err := x509.ParseCertificate(block.Certificate[0])
	if err != nil {
		return false
	}
	name := ""
	if len(leaf.DNSNames) > 0 {
		name = leaf.DNSNames[0]
	} else if len(leaf.IPAddresses) > 0 {
		name = leaf.IPAddresses[0].String()
	}
	if name == "" {
		return false
	}
	addr := netip.MustParseAddrPort(d.n.Spec.Listen)
	host := addr.Addr().String()
	if addr.Addr().IsUnspecified() {
		if addr.Addr().Is6() {
			host = "::1"
		} else {
			host = "127.0.0.1"
		}
	}
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 2 * time.Second}, Config: &tls.Config{RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS13}}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(addr.Port()))))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
func (r *Runtime) observeRepository(ctx context.Context, d repositoryDesired, step string) (executor.Observation, error) {
	ready, err := r.repositoryDataReady(ctx, d)
	if err != nil {
		return executor.Conflict, err
	}
	if step == "prepare-repository" {
		return truth(ready && r.repositoryMaterialReady(d)), nil
	}
	if !ready {
		return executor.Conflict, fault("repository_data_missing")
	}
	if step == "pull-repository-image" {
		id, err := r.Docker.Image(ctx, repository.Image)
		return truth(id != ""), err
	}
	c, err := r.ownedRepository(ctx, d)
	if err != nil {
		return executor.Unknown, err
	}
	current, err := r.currentRepository(ctx, d, c)
	if err != nil {
		return executor.Unknown, err
	}
	switch step {
	case "stop-repository":
		return truth(c == nil || current || !c.State.Running && !c.State.Restarting && c.HostConfig.RestartPolicy.IsNone()), nil
	case "remove-repository":
		return truth(c == nil || current), nil
	case "create-repository":
		if c != nil && !current {
			return executor.Conflict, fault("repository_config_conflict")
		}
		return truth(current), nil
	case "start-repository":
		p := r.repositoryConfiguration(d).HostConfig.RestartPolicy
		return truth(current && c.State.Running && !c.State.Restarting && c.HostConfig.RestartPolicy.IsSame(&p)), nil
	case "check-repository":
		return truth(current && c.State.Running && !c.State.Restarting && r.repositoryHealthy(ctx, d)), nil
	}
	return executor.Unknown, fault("invalid_repository_step")
}
func (r *Runtime) applyRepository(ctx context.Context, d repositoryDesired, step string) error {
	if step == "prepare-repository" {
		return r.prepareRepository(ctx, d)
	}
	ready, err := r.repositoryDataReady(ctx, d)
	if err != nil {
		return err
	}
	if !ready {
		return fault("repository_data_missing")
	}
	if step == "pull-repository-image" {
		return r.Docker.Pull(ctx, repository.Image)
	}
	c, err := r.ownedRepository(ctx, d)
	if err != nil {
		return err
	}
	current, err := r.currentRepository(ctx, d, c)
	if err != nil {
		return err
	}
	switch step {
	case "stop-repository":
		if c != nil && !current {
			if err = r.Docker.RestartPolicy(ctx, c.ID, container.RestartPolicy{Name: container.RestartPolicyDisabled}); err != nil {
				return err
			}
			return r.Docker.Stop(ctx, c.ID)
		}
	case "remove-repository":
		if c != nil && !current {
			if c.State.Running || c.State.Restarting || !c.HostConfig.RestartPolicy.IsNone() {
				return fault("repository_not_stopped")
			}
			return r.Docker.Remove(ctx, c.ID)
		}
	case "create-repository":
		if c == nil {
			return r.Docker.Create(ctx, r.repositoryConfiguration(d))
		}
	case "start-repository":
		if !current {
			return fault("repository_config_conflict")
		}
		if err = r.Docker.RestartPolicy(ctx, c.ID, r.repositoryConfiguration(d).HostConfig.RestartPolicy); err != nil {
			return err
		}
		if !c.State.Running {
			return r.Docker.Start(ctx, c.ID)
		}
	}
	return nil
}
func (r *Runtime) reconcileRepository(ctx context.Context, resource state.Resource) error {
	d, err := decodeRepository(state.Operation{Generation: resource.Generation}, resource.Document)
	if err != nil {
		return err
	}
	observation := store.RuntimeObservation{Generation: d.generation, State: "unknown", Health: "unknown", ObservedAt: time.Now().UTC()}
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ready, err := r.repositoryDataReady(check, d)
	repair := false
	if err == nil && ready {
		c, e := r.ownedRepository(check, d)
		err = e
		if err == nil {
			if c == nil {
				observation.State = "missing"
				repair = true
			} else {
				observation.ContainerID = c.ID
				observation.State = string(c.State.Status)
				current, e := r.currentRepository(check, d, c)
				err = e
				p := r.repositoryConfiguration(d).HostConfig.RestartPolicy
				repair = e == nil && (!current || !c.State.Running && !c.State.Restarting || !c.HostConfig.RestartPolicy.IsSame(&p))
				if current && c.State.Running {
					if r.repositoryHealthy(check, d) {
						observation.Health = "healthy"
					} else {
						observation.Health = "unhealthy"
					}
				}
			}
		}
	}
	if err != nil {
		observation.ErrorCode = "repository_unavailable"
		var f *executor.Fault
		if errors.As(err, &f) {
			observation.ErrorCode = f.Code
		}
	}
	if repair && resource.AppliedGeneration == resource.Generation {
		_, err = r.Store.EnqueueRepositoryReconcile(ctx, resource.Ref.ID, resource.Generation, time.Now())
		if errors.Is(err, store.ErrRepairLimit) {
			observation.ErrorCode = "repair_limit"
		} else if err != nil {
			return err
		}
	}
	return r.Store.ObserveRepository(ctx, resource.Ref.ID, observation)
}
