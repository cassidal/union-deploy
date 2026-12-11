// Package doctor performs read-only host diagnostics. It never opens state.db,
// applies migrations, starts services or changes Docker resources.
package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"uniondeploy/internal/process"
	"uniondeploy/internal/store"
	"uniondeploy/internal/wire"
)

const (
	DockerVersion     = "29.9.2"
	ResticVersion     = "0.19.1"
	RestServerVersion = "0.14.0"
	MinimumFreeBytes  = uint64(1 << 30)
)

type Options struct {
	StateDir, DockerSocket string
	SQLiteOnly             bool
}
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}
type Report struct {
	Platform            string  `json:"platform"`
	EnvironmentReady    bool    `json:"environmentReady"`
	DeploymentReadiness string  `json:"deploymentReadiness"`
	Checks              []Check `json:"checks"`
}

func Run(ctx context.Context, options Options) Report {
	r := Report{Platform: runtime.GOOS + "/" + runtime.GOARCH, DeploymentReadiness: "not-checked", Checks: []Check{}}
	add := func(name, status, detail string) { r.Checks = append(r.Checks, Check{name, status, detail}) }
	version, err := store.CheckDriver(ctx)
	if err != nil {
		add("sqlite", "error", "driver transaction check failed")
	} else {
		add("sqlite", "ok", version)
	}
	if options.SQLiteOnly {
		return r
	}
	if r.Platform != "linux/amd64" {
		add("platform", "error", "supported deployment platform is linux/amd64")
	} else {
		add("platform", "ok", r.Platform)
	}
	if version := supportedUbuntuVersion("/etc/os-release"); version != "" {
		add("os", "ok", "Ubuntu "+version)
	} else {
		add("os", "error", "expected Ubuntu 24.04 or 26.04")
	}
	if info, err := os.Stat("/run/systemd/system"); err != nil || !info.IsDir() {
		add("systemd", "error", "systemd is not running as the host service manager")
	} else {
		add("systemd", "ok", "host service manager present")
	}
	if os.Geteuid() != 0 {
		add("identity", "error", "production service requires root")
	} else {
		add("identity", "ok", "root")
	}
	status, detail := checkDirectory(options.StateDir)
	add("state-directory", status, detail)
	parent := options.StateDir
	for {
		if _, err := os.Stat(parent); err == nil {
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(parent, &fs); err != nil {
		add("disk", "error", "cannot query filesystem capacity")
	} else {
		free := uint64(fs.Bavail) * uint64(fs.Bsize)
		status := "ok"
		if free < MinimumFreeBytes {
			status = "error"
		}
		add("disk", status, fmt.Sprintf("available_bytes=%d minimum_bytes=%d; application staging needs additional capacity", free, MinimumFreeBytes))
	}
	status, detail = checkDocker(ctx, options.DockerSocket)
	add("docker", status, detail)
	m := process.New(250 * time.Millisecond)
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = m.Shutdown(stop)
	}()
	for _, tool := range []struct {
		name, want string
		args       []string
	}{
		{"restic", ResticVersion, []string{"version"}},
	} {
		executable := "/usr/local/bin/" + tool.name
		_, err := os.Stat(executable)
		if err != nil {
			add(tool.name, "error", "executable not found")
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		result, err := m.Run(checkCtx, executable, tool.args)
		cancel()
		if err != nil || result.Truncated {
			add(tool.name, "error", "version command failed or exceeded output limit")
			continue
		}
		version := extractVersion(string(result.Stdout)+"\n"+string(result.Stderr), tool.name)
		if version == "" {
			add(tool.name, "error", "unrecognized version output")
		} else if version != tool.want {
			add(tool.name, "warning", "found "+version+"; pinned integration baseline is "+tool.want)
		} else {
			add(tool.name, "ok", version)
		}
	}
	add("rest-server", "ok", RestServerVersion+"; embedded handler in managed repository container")
	r.EnvironmentReady = true
	for _, check := range r.Checks {
		if check.Status != "ok" {
			r.EnvironmentReady = false
		}
	}
	return r
}

func supportedUbuntuVersion(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	values := make(map[string]string)
	for _, line := range strings.Split(string(b), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			values[key] = strings.Trim(value, "\"'")
		}
	}
	version := values["VERSION_ID"]
	if values["ID"] == "ubuntu" && (version == "24.04" || version == "26.04") {
		return version
	}
	return ""
}

func checkDirectory(dir string) (string, string) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return "error", "state directory must be an absolute, non-root clean path"
	}
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		parent := filepath.Dir(dir)
		for {
			if _, err := os.Stat(parent); err == nil {
				break
			}
			next := filepath.Dir(parent)
			if next == parent {
				break
			}
			parent = next
		}
		if unix.Access(parent, unix.W_OK|unix.X_OK) != nil {
			return "error", "parent directory is not writable"
		}
		return "ok", "absent; serve will create private directories"
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return "error", "existing state directory must be private and not a symlink"
	}
	var stat unix.Stat_t
	if unix.Stat(dir, &stat) != nil || stat.Uid != uint32(os.Geteuid()) || unix.Access(dir, unix.W_OK|unix.X_OK) != nil {
		return "error", "state directory has wrong ownership or access"
	}
	return "ok", "private directory is accessible; database was not opened"
}

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func extractVersion(output, name string) string {
	pattern := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `\s+v?([0-9]+\.[0-9]+\.[0-9]+)(?:\s|$)`)
	match := pattern.FindStringSubmatch(strings.TrimSpace(output))
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func checkDocker(ctx context.Context, socket string) (string, string) {
	if !filepath.IsAbs(socket) {
		return "error", "Docker socket must be an absolute path"
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/version", nil)
	if err != nil {
		return "error", "cannot prepare Docker check"
	}
	response, err := client.Do(req)
	if err != nil {
		return "error", "Docker Engine is unreachable through the configured Unix socket"
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "error", "Docker version endpoint returned an error"
	}
	b, err := wire.Read(response.Body)
	if err != nil {
		return "error", "invalid Docker version response"
	}
	var v struct{ Version, APIVersion, MinAPIVersion, Os, Arch string }
	if json.Unmarshal(b, &v) != nil || !versionPattern.MatchString(v.Version) {
		return "error", "invalid Docker version response"
	}
	if v.Os != "linux" || v.Arch != "amd64" {
		return "error", "Docker server must be linux/amd64"
	}
	if !apiVersion(v.APIVersion) || !apiVersion(v.MinAPIVersion) {
		return "error", "Docker server did not report an API range"
	}
	detail := fmt.Sprintf("Engine %s; API %s..%s", v.Version, v.MinAPIVersion, v.APIVersion)
	if v.Version != DockerVersion {
		return "warning", detail + "; pinned integration baseline is " + DockerVersion
	}
	return "ok", detail + "; Docker runtime integration baseline"
}

func apiVersion(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 2 || parts[0] != "1" {
		return false
	}
	n, err := strconv.Atoi(parts[1])
	return err == nil && n >= 0 && n < 1000
}
