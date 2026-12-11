package bootstrap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/process"
	"uniondeploy/internal/transport"
)

type Command func(context.Context, inventory.Host, string, []byte) (string, error)
type Installer struct {
	Bundle  string
	Command Command
	Call    func(context.Context, inventory.Host, api.Request) (api.Response, error)
}

func (in Installer) Run(ctx context.Context, h inventory.Host, expected string, emit Emit) error {
	command := in.Command
	if command == nil {
		command = sshCommand
	}
	call := in.Call
	if call == nil {
		call = transport.Call
	}
	step := func(name string, fn func() error) error {
		if err := emit(Event{Step: name, Status: "running"}); err != nil {
			return err
		}
		if err := fn(); err != nil {
			return err
		}
		return emit(Event{Step: name, Status: "completed"})
	}
	var existing bool
	if err := step("preflight", func() error {
		out, err := command(ctx, h, preflightScript, nil)
		if err != nil {
			return err
		}
		fields := strings.Fields(out)
		if len(fields) != 2 || (fields[0] != "24.04" && fields[0] != "26.04") || (fields[1] != "present" && fields[1] != "absent") {
			return &Failure{"preflight_failed"}
		}
		existing = fields[1] == "present"
		return nil
	}); err != nil {
		return err
	}
	var data []byte
	var digest string
	if existing {
		for _, name := range []string{"bundle", "docker", "upload"} {
			if err := emit(Event{Step: name, Status: "skipped"}); err != nil {
				return err
			}
		}
	} else {
		if err := step("bundle", func() error {
			var err error
			data, digest, err = loadBundle(in.Bundle)
			if err != nil {
				return err
			}
			if expected != "" && digest != expected {
				return &Failure{"bundle_changed"}
			}
			return emit(Event{BundleSHA256: digest})
		}); err != nil {
			return err
		}
		if err := step("docker", func() error { _, err := command(ctx, h, locked(dockerScript), nil); return err }); err != nil {
			return err
		}
		if err := step("upload", func() error {
			// digest is locally computed hex, never browser or remote shell input.
			script := cacheScript + "\ntmp=$(mktemp /var/cache/union-bootstrap/.upload.XXXXXX)\ntrap 'rm -f -- \"$tmp\"' EXIT\ncat > \"$tmp\"\nprintf '%s  %s\\n' '" + digest + "' \"$tmp\" | sha256sum --check --strict >/dev/null\nmv -f -- \"$tmp\" /var/cache/union-bootstrap/" + digest + ".tar.gz\n"
			_, err := command(ctx, h, locked(script), data)
			return err
		}); err != nil {
			return err
		}
	}
	if err := step("install", func() error {
		script := "systemctl enable --now union-agent.service\n"
		if !existing {
			script = cacheScript + "\nprintf '%s\\n' '" + digest + "  /var/cache/union-bootstrap/" + digest + ".tar.gz' | sha256sum --check --strict >/dev/null\nwork=$(mktemp -d /var/cache/union-bootstrap/.install.XXXXXX)\ntrap 'rm -rf -- \"$work\"' EXIT\nprintf '%s\\n' '" + digest + "' > /var/cache/union-bootstrap/managed-install\ntar -xzf /var/cache/union-bootstrap/" + digest + ".tar.gz -C \"$work\"\n\"$work/install-agent.sh\" --start\n"
		}
		// The install script owns its own lock too. A disconnected previous attempt
		// may finish remotely; flock serializes a retry with that attempt.
		_, err := command(ctx, h, locked(script+"for i in $(seq 1 30); do test -S /run/union-agent/agent.sock && systemctl is-active --quiet union-agent.service && exit 0; sleep 1; done\nexit 1\n"), nil)
		return err
	}); err != nil {
		return err
	}
	return step("verify", func() error {
		response, err := call(ctx, h, api.Request{APIVersion: api.Version, Method: api.Capabilities})
		if err != nil || response.Error != nil {
			return &Failure{"agent_verification_failed"}
		}
		var caps struct {
			APIVersion string `json:"apiVersion"`
			Runtime    bool   `json:"runtimeEnabled"`
			Executor   bool   `json:"executorEnabled"`
			Scheduler  bool   `json:"schedulerEnabled"`
		}
		if json.Unmarshal(response.Result, &caps) != nil || caps.APIVersion != api.Version || !caps.Runtime || !caps.Executor || !caps.Scheduler {
			return &Failure{"agent_verification_failed"}
		}
		response, err = call(ctx, h, api.Request{APIVersion: api.Version, Method: api.Status})
		if err != nil || response.Error != nil {
			return &Failure{"agent_verification_failed"}
		}
		_, err = command(ctx, h, `set -eu
systemctl is-active --quiet docker.service union-agent.service
systemctl is-enabled --quiet union-agent.service
umask 077
report=$(mktemp /run/union-bootstrap-doctor.XXXXXX)
trap 'rm -f -- "$report"' EXIT
/usr/local/bin/union-agent doctor > "$report" || true
. /etc/os-release
python3 - "$report" "$ID:$VERSION_ID" <<'PY'
import json,sys
r=json.load(open(sys.argv[1]))
checks=r.get('checks',[])
# Previously installed agents only recognize 24.04. Allow their exact OS
# diagnostic only on the newly accepted release.
legacy_os = {'name':'os', 'status':'error', 'detail':'expected Ubuntu 24.04'}
assert checks and all(c['status']=='ok' or (sys.argv[2]=='ubuntu:26.04' and c==legacy_os) for c in checks)
PY
`, nil)
		if err != nil {
			return &Failure{"environment_verification_failed"}
		}
		if !existing {
			_, err = command(ctx, h, locked(cacheScript+"\nif [ -f /var/cache/union-bootstrap/managed-install ] && [ \"$(cat /var/cache/union-bootstrap/managed-install)\" = \""+digest+"\" ]; then rm -f /var/cache/union-bootstrap/managed-install; fi\n"), nil)
		}
		return err
	})
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func sshCommand(ctx context.Context, h inventory.Host, script string, input []byte) (string, error) {
	args, err := transport.Arguments(h)
	if err != nil {
		return "", &Failure{"invalid_host_configuration"}
	}
	args[len(args)-1] = "bash -c " + quote(script)
	m := process.New(250 * time.Millisecond)
	var env []string
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		env = append(env, "SSH_AUTH_SOCK="+socket)
	}
	result, err := m.RunCommand(ctx, process.Command{Executable: "/usr/bin/ssh", Args: args, Input: input, Environment: env, OutputLimit: 64 << 10})
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		diagnostic := string(result.Stderr)
		code := "remote_command_failed"
		if strings.Contains(diagnostic, "Host key verification failed") || strings.Contains(diagnostic, "REMOTE HOST IDENTIFICATION HAS CHANGED") {
			code = "ssh_host_key_failed"
		} else if strings.Contains(diagnostic, "Permission denied") {
			code = "ssh_auth_failed"
		} else if strings.Contains(diagnostic, "Connection timed out") || strings.Contains(diagnostic, "Connection refused") || strings.Contains(diagnostic, "Could not resolve hostname") {
			code = "ssh_connection_failed"
		}
		for _, c := range []string{"root_required", "unsupported_os", "unsupported_arch", "systemd_required", "docker_conflict", "unsafe_remote_path", "docker_version_unavailable", "agent_installation_conflict"} {
			if strings.Contains(diagnostic, "UNION_ERROR:"+c) {
				code = c
			}
		}
		return "", &Failure{code}
	}
	return string(result.Stdout), nil
}
func locked(script string) string {
	return "set -eu\numask 077\nexec 9>/run/union-bootstrap.lock\nflock -w 300 9\n" + script
}

const preflightScript = `set -eu
fail() { echo "UNION_ERROR:$1" >&2; exit 1; }
[ "$(id -u)" = 0 ] || fail root_required
. /etc/os-release
[ "$ID" = ubuntu ] && { [ "$VERSION_ID" = 24.04 ] || [ "$VERSION_ID" = 26.04 ]; } || fail unsupported_os
[ "$(uname -m)" = x86_64 ] || fail unsupported_arch
[ -d /run/systemd/system ] && command -v systemctl >/dev/null && command -v flock >/dev/null || fail systemd_required
# Do not overwrite a partial or foreign installation without operator repair.
if [ -L /usr/local/bin/union-agent ]; then fail agent_installation_conflict; fi
if [ -f /var/cache/union-bootstrap/managed-install ] && [ ! -L /var/cache/union-bootstrap ] && [ "$(stat -c '%a:%u' /var/cache/union-bootstrap)" = 700:0 ]; then
 agent=absent
elif [ -e /usr/local/bin/union-agent ]; then
 [ -x /usr/local/bin/union-agent ] || fail agent_installation_conflict
 systemctl cat union-agent.service >/dev/null 2>&1 || fail agent_installation_conflict
 agent=present
else
 agent=absent
fi
printf '%s %s\n' "$VERSION_ID" "$agent"
`
const cacheScript = `[ ! -L /var/cache/union-bootstrap ] || { echo UNION_ERROR:unsafe_remote_path >&2; exit 1; }
if [ -e /var/cache/union-bootstrap ]; then
 [ "$(stat -c '%a:%u' /var/cache/union-bootstrap)" = 700:0 ] && [ -d /var/cache/union-bootstrap ] || { echo UNION_ERROR:unsafe_remote_path >&2; exit 1; }
else
 mkdir -m 700 /var/cache/union-bootstrap
fi
`
const dockerScript = `
export DEBIAN_FRONTEND=noninteractive
if command -v docker >/dev/null; then
 if ! command -v python3 >/dev/null; then
  apt-get -o DPkg::Lock::Timeout=300 update -qq
  apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends python3
 fi
 systemctl enable --now docker.service
 docker version >/dev/null
 exit 0
fi
for package in docker.io docker-doc docker-compose docker-compose-v2 podman-docker containerd runc; do
 if dpkg-query -W -f='${Status}' "$package" 2>/dev/null | grep -q 'install ok installed'; then echo UNION_ERROR:docker_conflict >&2; exit 1; fi
done
export DEBIAN_FRONTEND=noninteractive
apt-get -o DPkg::Lock::Timeout=300 update -qq
apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends ca-certificates curl python3
install -m 0755 -d /etc/apt/keyrings
[ ! -L /etc/apt/keyrings/docker.asc ] && [ ! -L /etc/apt/sources.list.d/docker.sources ] || { echo UNION_ERROR:unsafe_remote_path >&2; exit 1; }
. /etc/os-release
key=$(mktemp /etc/apt/keyrings/.docker.XXXXXX)
trap 'rm -f -- "$key"' EXIT
curl --fail --silent --show-error --max-time 60 https://download.docker.com/linux/ubuntu/gpg -o "$key"
chmod 0644 "$key"
mv -f "$key" /etc/apt/keyrings/docker.asc
printf 'Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: %s\nComponents: stable\nArchitectures: amd64\nSigned-By: /etc/apt/keyrings/docker.asc\n' "$VERSION_CODENAME" > /etc/apt/sources.list.d/docker.sources
apt-get -o DPkg::Lock::Timeout=300 update -qq
version="5:29.9.2-1~ubuntu.${VERSION_ID}~${VERSION_CODENAME}"
apt-cache madison docker-ce | grep -F "$version" >/dev/null || { echo UNION_ERROR:docker_version_unavailable >&2; exit 1; }
apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends "docker-ce=$version" "docker-ce-cli=$version" containerd.io
systemctl enable --now docker.service
docker version >/dev/null
`

// Only a local CLI-configured release is executable. Validate before any host
// mutation; reject traversal, links, duplicate paths and decompression bombs.
func loadBundle(filename string) ([]byte, string, error) {
	fail := func() ([]byte, string, error) { return nil, "", &Failure{"invalid_bundle"} }
	f, err := os.Open(filename)
	if err != nil {
		return nil, "", &Failure{"bundle_not_found"}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 256<<20 {
		return fail()
	}
	data, err := io.ReadAll(io.LimitReader(f, (256<<20)+1))
	if err != nil || len(data) > 256<<20 {
		return fail()
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	side, err := os.Open(filename + ".sha256")
	if err != nil {
		return fail()
	}
	b, err := io.ReadAll(io.LimitReader(side, 4096))
	side.Close()
	fields := strings.Fields(string(b))
	if err != nil || len(fields) != 2 || fields[0] != digest {
		return fail()
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fail()
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, 512<<20))
	seen := map[string]bool{}
	var manifest []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail()
		}
		if h.Typeflag != tar.TypeReg || path.IsAbs(h.Name) || path.Clean(h.Name) != h.Name || h.Name == ".." || strings.HasPrefix(h.Name, "../") || strings.Contains(h.Name, "\\") || seen[h.Name] || h.Size < 0 || h.Size > 128<<20 {
			return fail()
		}
		seen[h.Name] = true
		if h.Name == "release.json" {
			if h.Size > 65536 {
				return fail()
			}
			manifest, err = io.ReadAll(tr)
			if err != nil {
				return fail()
			}
		}
	}
	var meta struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	}
	if json.Unmarshal(manifest, &meta) != nil || meta.OS != "linux" || meta.Architecture != "amd64" {
		return fail()
	}
	for _, name := range []string{"bin/union", "bin/union-agent", "bin/restic", "install-agent.sh", "union-agent.service", "SHA256SUMS"} {
		if !seen[name] {
			return fail()
		}
	}
	return data, digest, nil
}
