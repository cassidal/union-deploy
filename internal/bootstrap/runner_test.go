package bootstrap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
)

func bundle(t *testing.T, extra string) string {
	t.Helper()
	p := filepath.Join(privateDir(t), "release.tar.gz")
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tr := tar.NewWriter(gz)
	files := map[string]string{"release.json": `{"os":"linux","architecture":"amd64"}`, "bin/union": "u", "bin/union-agent": "a", "bin/restic": "r", "install-agent.sh": "exit 0", "union-agent.service": "unit", "SHA256SUMS": "checks"}
	if extra != "" {
		files[extra] = "bad"
	}
	for n, s := range files {
		tr.WriteHeader(&tar.Header{Name: n, Mode: 0755, Size: int64(len(s)), Typeflag: tar.TypeReg})
		tr.Write([]byte(s))
	}
	tr.Close()
	gz.Close()
	os.WriteFile(p, b.Bytes(), 0600)
	sum := sha256.Sum256(b.Bytes())
	os.WriteFile(p+".sha256", []byte(fmt.Sprintf("%x  release.tar.gz\n", sum)), 0600)
	return p
}
func goodCall(_ context.Context, _ inventory.Host, r api.Request) (api.Response, error) {
	result := json.RawMessage(`{}`)
	if r.Method == api.Capabilities {
		result = json.RawMessage(`{"apiVersion":"union/v1","runtimeEnabled":true,"executorEnabled":true,"schedulerEnabled":true}`)
	}
	return api.Response{APIVersion: api.Version, Result: result}, nil
}
func TestInstallerFlowAndSafeScripts(t *testing.T) {
	p := bundle(t, "")
	var commands []string
	var events []Event
	var received []byte
	in := Installer{Bundle: p, Call: goodCall, Command: func(_ context.Context, _ inventory.Host, script string, input []byte) (string, error) {
		cmd := exec.Command("/bin/bash", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("invalid script: %s %s", out, script)
		}
		commands = append(commands, script)
		if script == preflightScript {
			return "26.04 absent\n", nil
		}
		if input != nil {
			received = append([]byte(nil), input...)
		}
		return "", nil
	}}
	if e := in.Run(context.Background(), host(), "", func(e Event) error { events = append(events, e); return nil }); e != nil {
		t.Fatal(e)
	}
	if len(commands) != 6 || len(received) == 0 {
		t.Fatal(len(commands), len(received))
	}
	completed := []string{}
	warning := false
	pinned := false
	for _, e := range events {
		if e.Status == "completed" {
			completed = append(completed, e.Step)
		}
		warning = warning || e.Warning != ""
		pinned = pinned || len(e.BundleSHA256) == 64
	}
	if strings.Join(completed, ",") != strings.Join(Steps, ",") || warning || !pinned {
		t.Fatal(events)
	}
}
func TestExistingAgentIsNotOverwritten(t *testing.T) {
	in := Installer{Bundle: "/missing", Call: goodCall, Command: func(_ context.Context, _ inventory.Host, s string, b []byte) (string, error) {
		if s == preflightScript {
			return "24.04 present", nil
		}
		if b != nil || strings.Contains(s, "apt-get") || strings.Contains(s, "tar -xzf") {
			t.Fatal("overwrote existing agent")
		}
		return "", nil
	}}
	if e := in.Run(context.Background(), host(), "", func(Event) error { return nil }); e != nil {
		t.Fatal(e)
	}
}
func TestBundleAndJournalFailurePrecedeMutations(t *testing.T) {
	for _, p := range []string{"/nonexistent", bundle(t, "../escape"), bundle(t, "")} {
		in := Installer{Bundle: p, Command: func(_ context.Context, _ inventory.Host, s string, b []byte) (string, error) {
			if s != preflightScript {
				t.Fatal("mutation before valid bundle")
			}
			return "24.04 absent", nil
		}}
		if e := in.Run(context.Background(), host(), strings.Repeat("a", 64), func(Event) error { return nil }); e == nil {
			t.Fatal("invalid bundle accepted")
		}
	}
	in := Installer{Command: func(context.Context, inventory.Host, string, []byte) (string, error) {
		t.Fatal("SSH after journal failure")
		return "", nil
	}}
	if e := in.Run(context.Background(), host(), "", func(Event) error { return fmt.Errorf("disk full") }); e == nil {
		t.Fatal("ignored durable log failure")
	}
}
func TestSSHQuotingIsLiteral(t *testing.T) {
	s := "printf '%s' 'literal $HOME `id`'\nprintf '%s' \"x\""
	cmd := exec.Command("/bin/bash", "-c", "bash -c "+quote(s))
	b, e := cmd.Output()
	if e != nil || string(b) != "literal $HOME `id`x" {
		t.Fatal(string(b), e)
	}
}
