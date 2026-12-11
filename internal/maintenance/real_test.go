package maintenance

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/process"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/repository"
)

func TestRealResticRetentionAndActiveUploadLock(t *testing.T) {
	executable, err := filepath.Abs("../../bin/tools/restic-" + runtime.GOOS + "_" + runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(executable); err != nil {
		t.Skip("pinned restic fixture unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	root := t.TempDir()
	os.Chmod(root, 0700)
	data := filepath.Join(root, "repositories", "vault", "data")
	os.MkdirAll(data, 0700)
	os.WriteFile(filepath.Join(data, repository.GateFile), nil, 0600)
	path := filepath.Join(data, "vault")
	environment := []string{"RESTIC_PASSWORD=fixture-test-key", "HOME=" + root, "TMPDIR=" + root}
	manager := process.New(100 * time.Millisecond)
	run := func(args ...string) []byte {
		result, e := manager.RunCommand(ctx, process.Command{Executable: executable, Args: append([]string{"--repo", path, "--no-cache", "--json"}, args...), Environment: environment, OutputLimit: 8 << 20})
		if e != nil {
			t.Fatalf("restic %s failed: %v", args[0], e)
		}
		return result.Stdout
	}
	run("init", "--repository-version", "2")
	var config struct {
		ID string `json:"id"`
	}
	json.Unmarshal(run("cat", "config"), &config)
	q := MaintenanceRequest{StateDir: root, ID: "vault", RepositoryID: config.ID, Owner: strings.Repeat("a", 32), NepodID: "vault", Password: "fixture-test-key", KeepLast: 1}
	source := filepath.Join(root, "source")
	os.Mkdir(source, 0700)
	args := []string{"backup", "--force", "--host", q.Owner, "--tag", "union-owner:" + q.Owner, "--tag", "union-nepod:vault", source}
	for i := 0; i < 3; i++ {
		os.WriteFile(filepath.Join(source, "value"), []byte(strings.Repeat(string(rune('a'+i)), 1024)), 0600)
		run(args...)
	}
	var snapshots []remote.Snapshot
	json.Unmarshal(run("snapshots"), &snapshots)
	if len(snapshots) != 3 {
		t.Fatal(len(snapshots))
	}
	q.Keep = []string{snapshots[0].ID}
	p, err := Maintain(ctx, q, executable, manager)
	if err != nil || len(p.Forget) != 1 {
		t.Fatal(p, err)
	}
	q.ConfirmPlan = p.Digest
	// A real shared restic lock survives across HTTP requests. Holding stdin open
	// keeps backup running while the administrative command attempts its check.
	child := exec.CommandContext(ctx, executable, "--repo", path, "--no-cache", "backup", "--stdin", "--stdin-filename", "pending")
	child.Env = environment
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		input.Close()
		if child.ProcessState == nil {
			child.Process.Kill()
			child.Wait()
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		files, _ := os.ReadDir(filepath.Join(path, "locks"))
		if len(files) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("upload did not acquire restic lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err = Maintain(ctx, q, executable, manager); err == nil {
		t.Fatal("maintenance ran during upload")
	}
	var after []remote.Snapshot
	json.Unmarshal(run("snapshots"), &after)
	if len(after) != 3 {
		t.Fatal("deleted during upload", len(after))
	}
	input.Write([]byte("pending fixture"))
	input.Close()
	if err = child.Wait(); err != nil {
		t.Fatal(err)
	}
	// The extra snapshot lacks scope tags and must survive pruning.
	p, err = Maintain(ctx, q, executable, manager)
	if err != nil || !p.Completed {
		t.Fatal(p, err)
	}
	json.Unmarshal(run("snapshots"), &after)
	if len(after) != 3 {
		t.Fatal("retention removed foreign history", len(after))
	}
	kept := map[string]bool{}
	for _, s := range after {
		kept[s.ID] = true
	}
	for _, id := range p.Keep {
		if !kept[id] {
			t.Fatal("lost pin", id)
		}
	}
	for _, id := range p.Forget {
		if kept[id] {
			t.Fatal("forgotten snapshot remains", id)
		}
	}
}
