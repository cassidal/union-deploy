package spec

import (
	_ "crypto/sha256" // Register the only image digest algorithm accepted in v1.
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
)

const MaxItems = 64

var (
	idPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}[a-z0-9]$|^[a-z0-9]$`)
	envPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func ValidateID(s string) error {
	if !idPattern.MatchString(s) {
		return errors.New("identifier must contain 1–64 lowercase letters, digits or interior hyphens")
	}
	return nil
}

func ValidKind(k Kind) bool {
	return k == KindNepod || k == KindBackupRepository || k == KindBackupDestination
}

// Legacy documents predate explicit profiles. Recognize the original Vaultwarden repository.
func (s NepodSpec) IsVaultwarden() bool {
	image, err := reference.ParseNormalizedNamed(s.Container.Image)
	return s.Profile == "" && err == nil && image.Name() == "docker.io/vaultwarden/server"
}

func (s NepodSpec) UsesVolumeBackup() bool {
	return !s.IsVaultwarden() && len(s.Data) > 0
}

func validateNepod(s NepodSpec) error {
	if s.State != StateRunning && s.State != StateSuspended {
		return errors.New("spec.state: expected running or suspended")
	}
	named, err := reference.ParseNormalizedNamed(s.Container.Image)
	if err != nil {
		return errors.New("spec.container.image: invalid image reference")
	}
	digested, ok := named.(reference.Digested)
	if !ok || digested.Digest().Algorithm().String() != "sha256" {
		return errors.New("spec.container.image: a sha256 digest is required")
	}
	if s.Profile != "" && s.Profile != DockerProfile {
		return errors.New("spec.profile: unknown service profile")
	}
	if s.InitialBackup != "" && (!ValidSHA256(s.InitialBackup) || !s.IsVaultwarden() || len(s.Data) != 1 || len(s.Container.Mounts) != 1 || s.Container.Mounts[0].Target != "/data") {
		return errors.New("spec.initialBackup: expected a Vaultwarden archive digest and a single /data volume")
	}
	if (s.Profile != DockerProfile && len(s.Data) == 0) || len(s.Data) > MaxItems {
		return errors.New("spec.data: expected 1–64 managed data directories")
	}
	data := make(map[string]bool)
	for _, d := range s.Data {
		if ValidateID(d.ID) != nil || data[d.ID] {
			return errors.New("spec.data: invalid or duplicate data identifier")
		}
		data[d.ID] = true
	}
	if len(s.Container.Mounts) > MaxItems {
		return errors.New("spec.container.mounts: expected 1–64 mounts")
	}
	used := make(map[string]bool)
	var targets []string
	for _, m := range s.Container.Mounts {
		if !data[m.Data] || used[m.Data] {
			return errors.New("spec.container.mounts: unknown or repeated data reference")
		}
		if !path.IsAbs(m.Target) || path.Clean(m.Target) != m.Target || m.Target == "/" || strings.ContainsAny(m.Target, "\\\x00\r\n") {
			return errors.New("spec.container.mounts: target must be a clean absolute container path other than root")
		}
		for _, previous := range targets {
			if m.Target == previous || strings.HasPrefix(m.Target, previous+"/") || strings.HasPrefix(previous, m.Target+"/") {
				return errors.New("spec.container.mounts: overlapping mount targets")
			}
		}
		used[m.Data] = true
		targets = append(targets, m.Target)
	}
	if len(used) != len(data) {
		return errors.New("spec.data: every data directory must be mounted")
	}
	if len(s.Container.Ports) == 0 || len(s.Container.Ports) > MaxItems {
		return errors.New("spec.container.ports: expected 1–64 loopback bindings")
	}
	bindings := make(map[string]bool)
	for _, p := range s.Container.Ports {
		if (p.HostIP != "127.0.0.1" && p.HostIP != "::1") || p.HostPort == 0 || p.ContainerPort == 0 {
			return errors.New("spec.container.ports: only explicit loopback addresses and nonzero ports are supported")
		}
		key := net.JoinHostPort(p.HostIP, strconv.Itoa(int(p.HostPort)))
		if bindings[key] {
			return errors.New("spec.container.ports: duplicate host binding")
		}
		bindings[key] = true
	}
	if err := validateHealth(s.Container.Healthcheck, bindings); err != nil {
		return err
	}
	if len(s.Container.Environment)+len(s.Container.Secrets) > MaxItems {
		return errors.New("spec.container: at most 64 environment entries are allowed")
	}
	for k, v := range s.Container.Environment {
		if !envPattern.MatchString(k) || strings.ContainsRune(v, '\x00') {
			return errors.New("spec.container.environment: invalid environment entry")
		}
		if _, exists := s.Container.Secrets[k]; exists {
			return errors.New("spec.container: environment and secrets must not share keys")
		}
	}
	for k, v := range s.Container.Secrets {
		if !envPattern.MatchString(k) || ValidateID(v) != nil {
			return errors.New("spec.container.secrets: invalid environment key or secret reference")
		}
	}
	if s.Backup != nil {
		if len(s.Data) == 0 {
			return errors.New("spec.backup: select at least one data volume")
		}
		if s.Backup.Method != "stop-and-copy" {
			return errors.New("spec.backup.method: only stop-and-copy is supported")
		}
		if !durationBetween(s.Backup.Every, time.Minute, 7*24*time.Hour) {
			return errors.New("spec.backup.every: expected a duration between 1m and 168h")
		}
		if len(s.Backup.Destinations) == 0 || len(s.Backup.Destinations) > MaxItems {
			return errors.New("spec.backup.destinations: expected 1–64 references")
		}
		seen := make(map[string]bool)
		for _, id := range s.Backup.Destinations {
			if ValidateID(id) != nil || seen[id] {
				return errors.New("spec.backup.destinations: invalid or duplicate reference")
			}
			seen[id] = true
		}
	}
	return nil
}

func validateHealth(h Healthcheck, bindings map[string]bool) error {
	if h.Type != "http" || !durationBetween(h.Timeout, time.Second, time.Minute) {
		return errors.New("spec.container.healthcheck: HTTP check with timeout between 1s and 1m is required")
	}
	u, err := url.Parse(h.URL)
	if err != nil || u == nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(h.URL, "#") || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("spec.container.healthcheck.url: expected HTTP(S) URL without credentials, query or fragment")
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	if !bindings[net.JoinHostPort(u.Hostname(), port)] {
		return errors.New("spec.container.healthcheck.url: must address a declared loopback binding")
	}
	return nil
}

func validateRepository(s BackupRepositorySpec) error {
	addr, err := netip.ParseAddrPort(s.Listen)
	if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" || addr.Addr().IsMulticast() {
		return errors.New("spec.listen: expected IP address and nonzero port")
	}
	if s.QuotaBytes <= 0 {
		return errors.New("spec.quotaBytes: a positive quota is required")
	}
	if !s.AppendOnly {
		return errors.New("spec.appendOnly: must be true")
	}
	for _, ref := range []string{s.TLSCertSecret, s.TLSKeySecret, s.HTPasswdSecret} {
		if ValidateID(ref) != nil {
			return errors.New("spec: valid TLS certificate, key and htpasswd secret references are required")
		}
	}
	return nil
}

func validateDestination(s BackupDestinationSpec) error {
	u, err := url.Parse(s.URL)
	if err != nil || u == nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(s.URL, "#") {
		return errors.New("spec.url: expected HTTPS URL without credentials, query or fragment")
	}
	if strings.ContainsAny(u.Hostname(), "\\ \t\r\n") || !validRepositoryPath(u.Path) {
		return errors.New("spec.url: expected a host and clean repository path")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("spec.url: invalid port")
		}
	}
	for _, ref := range []string{s.CACertSecret, s.UsernameSecret, s.PasswordSecret, s.RepositoryKeySecret} {
		if ValidateID(ref) != nil {
			return errors.New("spec: valid CA, username, password and repository-key secret references are required")
		}
	}
	return nil
}

func validRepositoryPath(p string) bool {
	return p != "" && p != "/" && path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsAny(p, "\\\x00\r\n")
}

func durationBetween(s string, min, max time.Duration) bool {
	d, err := time.ParseDuration(s)
	return err == nil && d >= min && d <= max
}

// CollectReferences returns stable, deduplicated references for the future
// admission handler. It never resolves or reads secrets during offline validation.
func CollectReferences(r Resource) References {
	refs := References{Secrets: []string{}, Destinations: []string{}}
	switch r := r.(type) {
	case *Nepod:
		for _, ref := range r.Spec.Container.Secrets {
			refs.Secrets = append(refs.Secrets, ref)
		}
		if r.Spec.Backup != nil {
			refs.Destinations = append(refs.Destinations, r.Spec.Backup.Destinations...)
		}
	case *BackupRepository:
		refs.Secrets = append(refs.Secrets, r.Spec.TLSCertSecret, r.Spec.TLSKeySecret, r.Spec.HTPasswdSecret)
	case *BackupDestination:
		refs.Secrets = append(refs.Secrets, r.Spec.CACertSecret, r.Spec.UsernameSecret, r.Spec.PasswordSecret, r.Spec.RepositoryKeySecret)
	default:
		panic(fmt.Sprintf("unsupported resource type %T", r))
	}
	slices.Sort(refs.Secrets)
	refs.Secrets = slices.Compact(refs.Secrets)
	slices.Sort(refs.Destinations)
	refs.Destinations = slices.Compact(refs.Destinations)
	return refs
}

// Rest-server interprets these path components as protocol objects, never as
// repository directory names.
func ValidateRepositoryID(id string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	switch id {
	case "config", "data", "index", "keys", "locks", "snapshots":
		return errors.New("metadata.id: reserved repository path component")
	}
	return nil
}
