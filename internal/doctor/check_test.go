package doctor

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestPinnedVersionsMatchManifest(t *testing.T) {
	b, err := os.ReadFile("../../toolchain.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Runtime map[string]string `json:"runtime"`
	}
	if err := json.Unmarshal(b, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Runtime["dockerEngine"] != DockerVersion {
		t.Fatal("version drift: dockerEngine")
	}
	for key, want := range map[string]string{"restic": ResticVersion, "restServer": RestServerVersion} {
		if manifest.Runtime[key] != want {
			t.Fatalf("version drift: %s", key)
		}
	}
}

func TestSupportedUbuntuVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "os-release")
	for _, tc := range []struct{ id, version, want string }{
		{"ubuntu", "24.04", "24.04"},
		{"ubuntu", "26.04", "26.04"},
		{"ubuntu", "26.10", ""},
		{"debian", "26.04", ""},
	} {
		if err := os.WriteFile(path, []byte("ID="+tc.id+"\nVERSION_ID=\""+tc.version+"\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := supportedUbuntuVersion(path); got != tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.id, tc.version, got, tc.want)
		}
	}
}

func TestReadOnlyDirectoryChecks(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if status, _ := checkDirectory(dir); status != "ok" {
		t.Fatal("writable missing directory rejected")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("doctor created state directory")
	}
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if status, _ := checkDirectory(dir); status != "error" {
		t.Fatal("insecure directory accepted")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if status, _ := checkDirectory(dir); status != "ok" {
		t.Fatal("private directory rejected")
	}
}

func TestDockerVersionThroughUnixSocket(t *testing.T) {
	// Keep AF_UNIX path short on macOS (104-byte limit).
	dir, err := os.MkdirTemp("/tmp", "union-doctor-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/version" {
			t.Error("unexpected modifying request")
			w.WriteHeader(400)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"Version": DockerVersion, "ApiVersion": "1.56", "MinAPIVersion": "1.40", "Os": "linux", "Arch": "amd64"})
	})}
	go server.Serve(listener)
	defer server.Close()
	if status, detail := checkDocker(context.Background(), socket); status != "ok" {
		t.Fatalf("Docker check: %s %s", status, detail)
	}
}

func TestVersionExtractionDoesNotEchoArbitraryOutput(t *testing.T) {
	if v := extractVersion("restic 0.19.1 compiled with go1.26.1", "restic"); v != ResticVersion {
		t.Fatal(v)
	}
	if v := extractVersion("rest-server 0.14.0 (build)", "rest-server"); v != RestServerVersion {
		t.Fatal(v)
	}
	if v := extractVersion("private-token=secret-value", "restic"); v != "" {
		t.Fatal("unexpected version output accepted")
	}
}
