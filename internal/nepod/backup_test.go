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
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/executor"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func backupFixture(t *testing.T) (*Runtime, *fakeDocker, *spec.Nepod) {
	t.Helper()
	r, f, n := fixture(t)
	prepareBackupFixture(t, r, f, n)
	var err error
	data := r.dataPath("vault", "vault-data")
	for _, dir := range []string{"attachments", "sends"} {
		os.Mkdir(filepath.Join(data, dir), 0700)
	}
	for name, value := range map[string]string{"db.sqlite3": "SQLite format 3\x00fixture-record", "db.sqlite3-wal": "matching-wal", "attachments/blob": "attachment-bytes", "sends/blob": "send-bytes", "rsa_key.pem": "private-key", "config.json": "{}"} {
		if err = os.WriteFile(filepath.Join(data, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return r, f, n
}
func prepareBackupFixture(t *testing.T, r *Runtime, f *fakeDocker, n *spec.Nepod) {
	t.Helper()
	ctx := context.Background()
	d := desiredFor(t, n, 1)
	apply := accept(t, r, n, "initial", 0)
	var err error
	for _, action := range []store.ExecutionAction{store.Claim, store.Intent, store.StepDone, store.Finish} {
		apply, err = r.Store.Move(ctx, apply.ID, apply.Revision, action, strings.Repeat("a", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = r.prepareData(ctx, n); err != nil {
		t.Fatal(err)
	}
	f.Pull(ctx, n.Spec.Container.Image)
	config, err := r.configuration(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	f.Create(ctx, config)
	f.Start(ctx, "")
	f.RestartPolicy(ctx, "", policy(d))
}

func TestDockerVolumeBackupAndRestore(t *testing.T) {
	r, f, n := fixture(t)
	n.Spec.Profile = spec.DockerProfile
	n.Spec.Container.Image = "example/app@sha256:" + strings.Repeat("a", 64)
	n.Spec.Data = []spec.Data{{ID: "uploads"}, {ID: "logs"}}
	n.Spec.Container.Mounts = []spec.Mount{{Data: "uploads", Target: "/uploads"}, {Data: "logs", Target: "/logs"}}
	prepareBackupFixture(t, r, f, n)
	for _, volume := range n.Spec.Data {
		if err := os.WriteFile(filepath.Join(r.dataPath(n.Metadata.ID, volume.ID), "entry"), []byte(volume.ID), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := enqueueBackup(t, r, "volumes")
	engine := runEngine(t, r)
	waitBackup(t, r, b, "ready")
	engine.Stop()
	if err := engine.Wait(); err != nil {
		t.Fatal(err)
	}
	assertResumed(t, r, f, b)
	op := claimRestore(t, r, b)
	if err := r.runRestore(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	result, err := r.Store.LocalRestore(context.Background(), op.ID)
	if err != nil || result.Phase != "verified" || result.ContainerID != "" {
		t.Fatalf("restore: %+v %v", result, err)
	}
	for _, volume := range n.Spec.Data {
		value, err := os.ReadFile(filepath.Join(r.restorePath(op.ID), "data", volume.ID, "entry"))
		if err != nil || string(value) != volume.ID {
			t.Fatalf("volume %s: %q, %v", volume.ID, value, err)
		}
	}
}
func enqueueBackup(t *testing.T, r *Runtime, key string) state.Operation {
	t.Helper()
	op, err := r.Store.AcceptBackup(context.Background(), key, "vault", 1)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
func waitBackup(t *testing.T, r *Runtime, op state.Operation, phase string) {
	t.Helper()
	eventually(t, func() bool {
		b, _ := r.Store.LocalBackup(context.Background(), op.ID)
		o, _ := r.Store.Operation(context.Background(), op.ID)
		return b.Phase == phase && (o.Status == state.Completed || o.Status == state.Failed)
	})
}
func assertResumed(t *testing.T, r *Runtime, f *fakeDocker, op state.Operation) {
	t.Helper()
	c, _ := f.Inspect(context.Background(), "")
	if !c.State.Running || c.HostConfig.RestartPolicy.MaximumRetryCount != 3 {
		t.Fatal("container not resumed")
	}
	held, _ := r.Store.Maintenance(context.Background(), op.Resource)
	if held != nil {
		t.Fatal("maintenance not released")
	}
}

func TestBackupSuccessAndMaintenance(t *testing.T) {
	r, f, _ := backupFixture(t)
	ctx := context.Background()
	op := enqueueBackup(t, r, "backup")
	r.backupHook = func(phase string) error {
		if phase == "stopped" {
			c, _ := f.Inspect(ctx, "")
			if c.State.Running || !c.HostConfig.RestartPolicy.IsNone() {
				t.Error("copy while running")
			}
			if err := r.ReconcileOnce(ctx); err != nil {
				t.Error(err)
			}
			pending, _ := r.Store.Pending(ctx)
			if len(pending) != 1 || pending[0].ID != op.ID {
				t.Error("reconcile bypassed maintenance")
			}
		}
		return nil
	}
	runEngine(t, r)
	waitBackup(t, r, op, "ready")
	assertResumed(t, r, f, op)
	raw, err := os.ReadFile(filepath.Join(r.backupPath(op.ID, ".ready"), "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m backup.Manifest
	if err = json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m.Generation != 1 || m.OperationID != op.ID || m.Method != "stop-and-copy" || len(m.Entries) < 8 {
		t.Fatal("incomplete manifest")
	}
	for _, name := range []string{"db.sqlite3", "db.sqlite3-wal", "attachments/blob", "sends/blob", "rsa_key.pem", "config.json"} {
		source, _ := os.ReadFile(filepath.Join(r.dataPath("vault", "vault-data"), name))
		saved, err := os.ReadFile(filepath.Join(r.backupPath(op.ID, ".ready"), "data", name))
		if err != nil || string(source) != string(saved) {
			t.Fatalf("missing %s", name)
		}
	}
	if _, err := os.Stat(r.backupPath(op.ID, ".partial")); !os.IsNotExist(err) {
		t.Fatal("partial retained")
	}
	resource, _ := r.Store.Resource(ctx, op.Resource)
	if resource.Generation != 1 || resource.AppliedGeneration != 1 {
		t.Fatal("backup changed generation")
	}
}
func TestBackupCopyFailureAndTimeoutResume(t *testing.T) {
	for _, code := range []string{"disk", "timeout", "publication"} {
		t.Run(code, func(t *testing.T) {
			r, f, _ := backupFixture(t)
			op := enqueueBackup(t, r, "backup")
			r.backupHook = func(phase string) error {
				if phase == "stopped" && code != "publication" {
					if code == "timeout" {
						return context.DeadlineExceeded
					}
					return syscall.ENOSPC
				}
				if phase == "published" && code == "publication" {
					return errors.New("publication failure")
				}
				return nil
			}
			runEngine(t, r)
			waitBackup(t, r, op, "failed")
			assertResumed(t, r, f, op)
			for _, suffix := range []string{".partial", ".ready"} {
				if _, err := os.Stat(r.backupPath(op.ID, suffix)); !os.IsNotExist(err) {
					t.Fatal("failed copy published")
				}
			}
		})
	}
}
func TestBackupHonorsNewSuspendedIntent(t *testing.T) {
	r, f, n := backupFixture(t)
	op := enqueueBackup(t, r, "backup")
	r.backupHook = func(phase string) error {
		if phase == "stopped" {
			n.Spec.State = spec.StateSuspended
			accept(t, r, n, "suspend", 1)
			return errors.New("copy failure")
		}
		return nil
	}
	e, err := executor.New(r.Store, executor.Registry{executor.Key{Kind: spec.KindNepod, Type: "backup"}: r.backupPlan}, executor.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	e.Start(context.Background())
	defer func() { e.Stop(); e.Wait() }()
	waitBackup(t, r, op, "failed")
	c, _ := f.Inspect(context.Background(), "")
	if c.State.Running || !c.HostConfig.RestartPolicy.IsNone() {
		t.Fatal("resumed despite suspended intent")
	}
}
func TestBackupPreflightFailureDoesNotStopContainer(t *testing.T) {
	r, f, _ := backupFixture(t)
	os.Symlink("/etc/passwd", filepath.Join(r.dataPath("vault", "vault-data"), "escape"))
	op := enqueueBackup(t, r, "backup")
	runEngine(t, r)
	waitBackup(t, r, op, "failed")
	assertResumed(t, r, f, op)
	if f.stops != 0 {
		t.Fatal("stopped before preflight")
	}
}

func TestBackupCancellationStillRestoresContainer(t *testing.T) {
	r, f, n := backupFixture(t)
	op := enqueueBackup(t, r, "cancelled")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var err error
	op, err = r.Store.Move(ctx, op.ID, op.Revision, store.Claim, strings.Repeat("a", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	r.backupHook = func(phase string) error {
		if phase == "stopped" {
			cancel()
		}
		return nil
	}
	doc, _ := json.Marshal(n)
	if err = r.runBackup(ctx, op, desiredFor(t, n, 1), doc); err != nil {
		t.Fatal(err)
	}
	c, _ := f.Inspect(context.Background(), "")
	if !c.State.Running {
		t.Fatal("cancelled context prevented compensation")
	}
	b, _ := r.Store.LocalBackup(context.Background(), op.ID)
	if b.Phase != "failed" || b.StagingReady {
		t.Fatal(b)
	}
}

func TestBackupResumesEvenWhenRecoveryJournalCannotBeWritten(t *testing.T) {
	r, f, n := backupFixture(t)
	ctx := context.Background()
	op := enqueueBackup(t, r, "journal-failure")
	var err error
	op, err = r.Store.Move(ctx, op.ID, op.Revision, store.Claim, strings.Repeat("b", 64), "claimed", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(r.Root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r.backupHook = func(phase string) error {
		if phase == "stopped" {
			_, err := db.Exec(`CREATE TRIGGER fail_backup_journal BEFORE UPDATE ON local_backups WHEN NEW.phase='recovering' BEGIN SELECT RAISE(ABORT,'disk failure fixture'); END`)
			if err != nil {
				t.Fatal(err)
			}
			return syscall.ENOSPC
		}
		return nil
	}
	doc, _ := json.Marshal(n)
	if err = r.runBackup(ctx, op, desiredFor(t, n, 1), doc); err == nil {
		t.Fatal("journal failure not propagated")
	}
	c, _ := f.Inspect(ctx, "")
	if !c.State.Running {
		t.Fatal("journal failure prevented resume")
	}
	held, _ := r.Store.Maintenance(ctx, op.Resource)
	if held == nil {
		t.Fatal("released fence without persistence")
	}
	if _, err = db.Exec("DROP TRIGGER fail_backup_journal"); err != nil {
		t.Fatal(err)
	}
	if err = r.recoverBackup(op, desiredFor(t, n, 1), "backup_interrupted"); err != nil {
		t.Fatal(err)
	}
	b, _ := r.Store.LocalBackup(ctx, op.ID)
	if b.Phase != "failed" {
		t.Fatal(b)
	}
}

// A real child dies at each boundary; Docker state survives in a separate,
// fsynced file, independently of the SQLite transaction and worker process.
func TestBackupSIGKILLRecovery(t *testing.T) {
	for _, point := range []string{"prepared", "stopped", "copied", "resumed", "published"} {
		t.Run(point, func(t *testing.T) {
			r, f, _ := backupFixture(t)
			op := enqueueBackup(t, r, "crash")
			root := r.Root
			c, _ := f.Inspect(context.Background(), "")
			raw, _ := json.Marshal(c)
			dockerState := filepath.Join(root, "docker-fixture.json")
			os.WriteFile(dockerState, raw, 0600)
			r.Store.Close()
			cmd := exec.Command(os.Args[0], "-test.run=^TestBackupCrashHelper$")
			cmd.Env = append(os.Environ(), "UNION_BACKUP_CRASH_ROOT="+root, "UNION_BACKUP_CRASH_POINT="+point)
			output, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("child did not crash: %s", output)
			}
			exit, ok := err.(*exec.ExitError)
			if !ok || !strings.Contains(exit.Error(), "killed") {
				t.Fatalf("unexpected child failure: %v %s", err, output)
			}
			s, err := store.Open(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			raw, err = os.ReadFile(dockerState)
			if err != nil {
				t.Fatal(err)
			}
			var observed container.InspectResponse
			if err = json.Unmarshal(raw, &observed); err != nil {
				t.Fatal(err)
			}
			restored := &fakeDocker{c: &observed, image: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
			runtime, err := New(context.Background(), s, restored, root)
			if err != nil {
				t.Fatal(err)
			}
			runEngine(t, runtime)
			waitBackup(t, runtime, op, "failed")
			assertResumed(t, runtime, restored, op)
			for _, suffix := range []string{".partial", ".ready"} {
				if _, err := os.Stat(runtime.backupPath(op.ID, suffix)); !os.IsNotExist(err) {
					t.Fatal("interrupted snapshot reused")
				}
			}
			b, _ := s.LocalBackup(context.Background(), op.ID)
			if b.ErrorCode != "backup_interrupted" {
				t.Fatal(b)
			}
		})
	}
}

type failingStart struct {
	*fakeDocker
	failures   int
	muFailures sync.Mutex
}

type uncleanStop struct{ *fakeDocker }

func (f *uncleanStop) Stop(ctx context.Context, id string) error {
	if err := f.fakeDocker.Stop(ctx, id); err != nil {
		return err
	}
	f.mu.Lock()
	f.c.State.ExitCode = 137
	f.mu.Unlock()
	return nil
}
func TestBackupRefusesForcedKillAsConsistentStop(t *testing.T) {
	r, f, _ := backupFixture(t)
	r.Docker = &uncleanStop{f}
	op := enqueueBackup(t, r, "unclean")
	runEngine(t, r)
	waitBackup(t, r, op, "failed")
	assertResumed(t, r, f, op)
	b, _ := r.Store.LocalBackup(context.Background(), op.ID)
	if b.ErrorCode != "backup_unclean_stop" || b.StagingReady {
		t.Fatal(b)
	}
}

func (f *failingStart) Start(ctx context.Context, id string) error {
	f.muFailures.Lock()
	fail := f.failures > 0
	if fail {
		f.failures--
	}
	f.muFailures.Unlock()
	if fail {
		return errors.New("daemon unavailable")
	}
	return f.fakeDocker.Start(ctx, id)
}
func TestBackupRecoveryOutlivesNormalRetryBudget(t *testing.T) {
	r, f, _ := backupFixture(t)
	r.Docker = &failingStart{fakeDocker: f, failures: 9}
	op := enqueueBackup(t, r, "backup")
	var copies int
	r.backupHook = func(phase string) error {
		if phase == "stopped" {
			copies++
			return errors.New("copy failed")
		}
		return nil
	}
	runEngine(t, r)
	waitBackup(t, r, op, "failed")
	assertResumed(t, r, f, op)
	if copies != 1 {
		t.Fatal("retried an interrupted copy")
	}
	e, err := r.Store.Execution(context.Background(), op.ID)
	if err != nil || e.Attempts <= 3 || e.Phase != "done" {
		t.Fatalf("compensation blocked: %+v %v", e, err)
	}
}
func TestBackupCrashHelper(t *testing.T) {
	root := os.Getenv("UNION_BACKUP_CRASH_ROOT")
	if root == "" {
		t.Skip("subprocess only")
	}
	ctx := context.Background()
	s, err := store.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	raw, err := os.ReadFile(filepath.Join(root, "docker-fixture.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c container.InspectResponse
	json.Unmarshal(raw, &c)
	f := &fakeDocker{c: &c, image: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	r, err := New(ctx, s, f, root)
	if err != nil {
		t.Fatal(err)
	}
	r.backupHook = func(phase string) error {
		if phase == os.Getenv("UNION_BACKUP_CRASH_POINT") {
			c, _ := f.Inspect(ctx, "")
			raw, _ := json.Marshal(c)
			out, err := os.OpenFile(filepath.Join(root, "docker-fixture.json"), os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				t.Fatal(err)
			}
			out.Write(raw)
			out.Sync()
			out.Close()
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}
		return nil
	}
	runEngine(t, r)
	time.Sleep(10 * time.Second)
	t.Fatal("crash boundary not reached")
}
