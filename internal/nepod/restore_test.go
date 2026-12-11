package nepod

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

// Independent candidate and production Docker objects. A wrong target would
// mutate production counters/state, which every test checks explicitly.
type restoreDocker struct {
	*fakeDocker
	candidate  *fakeDocker
	failRemove int
}

func (f *restoreDocker) isCandidate(id string) bool {
	return id == "restore-container" || strings.HasPrefix(id, "union-restore-")
}
func (f *restoreDocker) Inspect(ctx context.Context, id string) (*container.InspectResponse, error) {
	if f.isCandidate(id) {
		return f.candidate.Inspect(ctx, id)
	}
	return f.fakeDocker.Inspect(ctx, id)
}
func (f *restoreDocker) Create(ctx context.Context, o client.ContainerCreateOptions) error {
	if !f.isCandidate(o.Name) {
		return f.fakeDocker.Create(ctx, o)
	}
	err := f.candidate.Create(ctx, o)
	f.candidate.mu.Lock()
	if f.candidate.c != nil {
		f.candidate.c.ID = "restore-container"
	}
	f.candidate.mu.Unlock()
	return err
}
func (f *restoreDocker) Start(ctx context.Context, id string) error {
	if f.isCandidate(id) {
		return f.candidate.Start(ctx, id)
	}
	return f.fakeDocker.Start(ctx, id)
}
func (f *restoreDocker) Stop(ctx context.Context, id string) error {
	if f.isCandidate(id) {
		return f.candidate.Stop(ctx, id)
	}
	return f.fakeDocker.Stop(ctx, id)
}
func (f *restoreDocker) Remove(ctx context.Context, id string) error {
	if f.isCandidate(id) {
		if f.failRemove > 0 {
			f.failRemove--
			return errors.New("daemon offline")
		}
		return f.candidate.Remove(ctx, id)
	}
	return f.fakeDocker.Remove(ctx, id)
}
func (f *restoreDocker) RestartPolicy(ctx context.Context, id string, p container.RestartPolicy) error {
	if f.isCandidate(id) {
		return f.candidate.RestartPolicy(ctx, id, p)
	}
	return f.fakeDocker.RestartPolicy(ctx, id, p)
}
func (f *restoreDocker) ProbeVault(ctx context.Context, id string) (bool, error) {
	c, e := f.Inspect(ctx, id)
	return c != nil && c.State.Running, e
}

func restoreFixture(t *testing.T) (*Runtime, *restoreDocker, state.Operation) {
	t.Helper()
	r, f, _ := backupFixture(t)
	path := r.dataPath("vault", "vault-data")
	for _, name := range []string{"db.sqlite3", "db.sqlite3-wal"} {
		if err := os.Remove(filepath.Join(path, name)); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(path, "db.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE users(id TEXT); CREATE TABLE ciphers(id TEXT); CREATE TABLE attachments(id TEXT); INSERT INTO ciphers VALUES('saved-record');")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	b := enqueueBackup(t, r, "backup")
	engine := runEngine(t, r)
	waitBackup(t, r, b, "ready")
	engine.Stop()
	if err = engine.Wait(); err != nil {
		t.Fatal(err)
	}
	fleet := &restoreDocker{fakeDocker: f, candidate: &fakeDocker{image: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
	r.Docker = fleet
	// Restore must not need current secret files.
	if err = os.RemoveAll(filepath.Join(r.Root, "secrets")); err != nil {
		t.Fatal(err)
	}
	return r, fleet, b
}
func claimRestore(t *testing.T, r *Runtime, b state.Operation) state.Operation {
	t.Helper()
	ctx := context.Background()
	op, err := r.Store.AcceptRestore(ctx, "restore", "vault", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	op, err = r.Store.Move(ctx, op.ID, op.Revision, store.Claim, strings.Repeat("c", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func assertProduction(t *testing.T, f *restoreDocker, stops int) {
	t.Helper()
	c, _ := f.fakeDocker.Inspect(context.Background(), "")
	if c == nil || !c.State.Running || f.fakeDocker.stops != stops || f.fakeDocker.removes != 0 {
		t.Fatal("restore changed production")
	}
}
func TestRestoreIsolatedSuccess(t *testing.T) {
	r, f, b := restoreFixture(t)
	stops := f.fakeDocker.stops
	ctx := context.Background()
	op, err := r.Store.AcceptRestore(ctx, "restore", "vault", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	runEngine(t, r)
	eventually(t, func() bool { o, _ := r.Store.Operation(ctx, op.ID); return o.Status == state.Completed })
	v, err := r.Store.OperationView(ctx, op.ID)
	if err != nil || v.Restore == nil || v.Restore.Phase != "verified" || v.Restore.Directory == "" || len(v.Restore.Events) != 3 {
		t.Fatal(v, err)
	}
	c, _ := f.candidate.Inspect(ctx, "")
	if c == nil || c.State.Running || !c.HostConfig.NetworkMode.IsNone() || len(c.HostConfig.PortBindings) > 0 || !c.HostConfig.RestartPolicy.IsNone() || len(c.Mounts) != 1 || c.Mounts[0].Source != filepath.Join(r.restorePath(op.ID), "data") {
		t.Fatal("isolation or stop failed")
	}
	for _, e := range c.Config.Env {
		if strings.Contains(e, "ADMIN_TOKEN") || strings.Contains(e, "test-admin-secret") {
			t.Fatal("production secret copied")
		}
	}
	assertProduction(t, f, stops)
	raw, err := os.ReadFile(filepath.Join(r.restorePath(op.ID), "data", "attachments", "blob"))
	if err != nil || string(raw) != "attachment-bytes" {
		t.Fatal(err)
	}
	retry, err := r.Store.AcceptRestore(ctx, "restore", "vault", 1, b.ID)
	if err != nil || retry.ID != op.ID {
		t.Fatal(err)
	}
}
func TestRestoreRejectsCorruptionWithoutTouchingProduction(t *testing.T) {
	for _, kind := range []string{"changed", "missing", "extra", "manifest", "sqlite", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			r, f, b := restoreFixture(t)
			stops := f.fakeDocker.stops
			base := r.backupPath(b.ID, ".ready")
			switch kind {
			case "changed":
				os.WriteFile(filepath.Join(base, "data", "attachments", "blob"), []byte("changed"), 0600)
			case "missing":
				os.Remove(filepath.Join(base, "data", "attachments", "blob"))
			case "extra":
				os.WriteFile(filepath.Join(base, "data", "unexpected"), []byte("extra"), 0600)
			case "manifest":
				raw, _ := os.ReadFile(filepath.Join(base, "manifest.json"))
				os.WriteFile(filepath.Join(base, "manifest.json"), []byte(strings.Replace(string(raw), "union-backup/v2", "union-backup/v9", 1)), 0600)
			case "sqlite":
				// Corrupt a database AND update the hash in a freshly generated manifest:
				// SQLite validation must catch what file checksums alone cannot.
				os.WriteFile(filepath.Join(base, "data", "db.sqlite3"), []byte("SQLite format 3\x00broken"), 0600)
				rewriteRestoreManifest(t, base)
			case "symlink":
				os.Symlink(r.dataPath("vault", "vault-data"), filepath.Join(base, "data", "link"))
			}
			op := claimRestore(t, r, b)
			if err := r.runRestore(context.Background(), op); err != nil {
				t.Fatal(err)
			}
			v, _ := r.Store.LocalRestore(context.Background(), op.ID)
			if v.Phase != "failed" {
				t.Fatal(v)
			}
			if f.candidate.creates != 0 {
				t.Fatal("corrupt backup started")
			}
			if _, err := os.Stat(r.restorePath(op.ID)); !os.IsNotExist(err) {
				t.Fatal("incomplete restore retained")
			}
			assertProduction(t, f, stops)
		})
	}
}
func TestRestoreCleanupRetryAndCancellation(t *testing.T) {
	r, f, b := restoreFixture(t)
	op, err := r.Store.AcceptRestore(context.Background(), "restore", "vault", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.failRemove = 9
	r.restoreHook = func(point string) error {
		if point == "started" {
			return context.Canceled
		}
		return nil
	}
	runEngine(t, r)
	eventually(t, func() bool { o, _ := r.Store.Operation(context.Background(), op.ID); return o.Status == state.Failed })
	v, _ := r.Store.LocalRestore(context.Background(), op.ID)
	if v.ErrorCode != "restore_interrupted" {
		t.Fatal(v)
	}
	if f.candidate.creates != 1 || f.candidate.c != nil {
		t.Fatal("retry recreated candidate")
	}
	e, _ := r.Store.Execution(context.Background(), op.ID)
	if e.Attempts <= 3 {
		t.Fatal("normal retry budget incorrectly used")
	}
	assertProduction(t, f, 1)
}
func TestRestoreSIGKILLRecovery(t *testing.T) {
	for _, point := range []string{"prepared", "copied", "created", "started", "stopped", "verified"} {
		t.Run(point, func(t *testing.T) {
			r, f, b := restoreFixture(t)
			ctx := context.Background()
			op, err := r.Store.AcceptRestore(ctx, "restore", "vault", 1, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			root := r.Root
			saveRestoreDocker(t, root, f)
			r.Store.Close()
			cmd := exec.Command(os.Args[0], "-test.run=^TestRestoreCrashHelper$")
			cmd.Env = append(os.Environ(), "UNION_RESTORE_CRASH_ROOT="+root, "UNION_RESTORE_CRASH_POINT="+point)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || !strings.Contains(exit.Error(), "killed") {
				t.Fatalf("unexpected child: %v %s", err, output)
			}
			s, err := store.Open(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			fleet := loadRestoreDocker(t, root)
			runtime, err := New(ctx, s, fleet, root)
			if err != nil {
				t.Fatal(err)
			}
			runEngine(t, runtime)
			eventually(t, func() bool { o, _ := s.Operation(ctx, op.ID); return o.Status == state.Failed })
			v, _ := s.LocalRestore(ctx, op.ID)
			if v.ErrorCode != "restore_interrupted" || v.Directory != "" {
				t.Fatal(v)
			}
			if fleet.candidate.c != nil {
				t.Fatal("orphan container")
			}
			if _, err = os.Stat(runtime.restorePath(op.ID)); !os.IsNotExist(err) {
				t.Fatal("orphan directory")
			}
			assertProduction(t, fleet, 0)
			held, _ := s.Maintenance(ctx, op.Resource)
			if held != nil {
				t.Fatal("maintenance retained")
			}
		})
	}
}
func saveRestoreDocker(t *testing.T, root string, f *restoreDocker) {
	t.Helper()
	a, _ := f.fakeDocker.Inspect(context.Background(), "")
	b, _ := f.candidate.Inspect(context.Background(), "")
	raw, _ := json.Marshal([]*container.InspectResponse{a, b})
	file, err := os.OpenFile(filepath.Join(root, "restore-docker.json"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
}
func loadRestoreDocker(t *testing.T, root string) *restoreDocker {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "restore-docker.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cs []*container.InspectResponse
	if err = json.Unmarshal(raw, &cs); err != nil {
		t.Fatal(err)
	}
	return &restoreDocker{fakeDocker: &fakeDocker{c: cs[0], image: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, candidate: &fakeDocker{c: cs[1], image: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
}
func TestRestoreCrashHelper(t *testing.T) {
	root := os.Getenv("UNION_RESTORE_CRASH_ROOT")
	if root == "" {
		t.Skip("subprocess only")
	}
	s, err := store.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f := loadRestoreDocker(t, root)
	r, err := New(context.Background(), s, f, root)
	if err != nil {
		t.Fatal(err)
	}
	r.restoreHook = func(point string) error {
		saveRestoreDocker(t, root, f)
		if point == os.Getenv("UNION_RESTORE_CRASH_POINT") {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	}
	runEngine(t, r)
	time.Sleep(10 * time.Second)
	t.Fatal("crash hook not reached")
}

func rewriteRestoreManifest(t *testing.T, base string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(base, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m backup.Manifest
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	entries, _, err := backup.Walk(context.Background(), filepath.Join(base, "data"), filepath.Join(t.TempDir(), "copy"), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	m.Entries = entries
	raw, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(base, "manifest.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreRecoveryCannotRemoveForeignContainer(t *testing.T) {
	r, f, b := restoreFixture(t)
	op := claimRestore(t, r, b)
	stops := f.fakeDocker.stops
	r.restoreHook = func(point string) error {
		if point == "created" {
			f.candidate.mu.Lock()
			f.candidate.c.Config.Labels[restoreLabel] = "another-operation"
			f.candidate.mu.Unlock()
			return context.Canceled
		}
		return nil
	}
	if err := r.runRestore(context.Background(), op); err == nil {
		t.Fatal("foreign replacement ignored")
	}
	if f.candidate.stops != 0 || f.candidate.removes != 0 {
		t.Fatal("foreign container touched")
	}
	v, _ := r.Store.LocalRestore(context.Background(), op.ID)
	if v.Phase != "recovering" {
		t.Fatal(v)
	}
	held, _ := r.Store.Maintenance(context.Background(), op.Resource)
	if held == nil {
		t.Fatal("released unresolved maintenance")
	}
	assertProduction(t, f, stops)
}
func TestRestoreReadyIsNeverCleanedByRecovery(t *testing.T) {
	r, f, b := restoreFixture(t)
	op := claimRestore(t, r, b)
	if err := r.runRestore(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	if err := r.recoverRestore(op, "restore_interrupted"); err != nil {
		t.Fatal(err)
	}
	v, _ := r.Store.LocalRestore(context.Background(), op.ID)
	if v.Phase != "verified" || f.candidate.removes != 0 {
		t.Fatal("committed restore discarded", v)
	}
	if _, err := os.Stat(r.restorePath(op.ID)); err != nil {
		t.Fatal(err)
	}
}
func TestRestoreDoesNotActivateDuringNewApply(t *testing.T) {
	r, f, b := restoreFixture(t)
	op := claimRestore(t, r, b)
	ctx := context.Background()
	r.restoreHook = func(point string) error {
		if point == "copied" {
			resource, err := r.Store.Resource(ctx, op.Resource)
			if err != nil {
				return err
			}
			d, err := decode(op, resource.Document)
			if err != nil {
				return err
			}
			d.n.Spec.State = "suspended"
			doc, _ := json.Marshal(d.n)
			_, err = r.Store.Accept(ctx, "newer", 1, doc)
			return err
		}
		return nil
	}
	if err := r.runRestore(ctx, op); err != nil {
		t.Fatal(err)
	}
	resource, _ := r.Store.Resource(ctx, op.Resource)
	if resource.Generation != 2 || resource.AppliedGeneration != 1 {
		t.Fatal("restore activated a generation")
	}
	assertProduction(t, f, 1)
}
