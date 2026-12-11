package nepod

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func TestStagingCountLimitPreservesUndeliveredAndDoesNotStopVault(t *testing.T) {
	r, f, b := restoreFixture(t)
	r.Limits = StagingLimits{128 << 20, 1}
	next := enqueueBackup(t, r, "overflow")
	runEngine(t, r)
	waitBackup(t, r, next, "failed")
	v, err := r.Store.LocalBackup(context.Background(), next.ID)
	if err != nil || v.ErrorCode != "staging_limit" {
		t.Fatal(v, err)
	}
	if _, err = os.Stat(r.backupPath(b.ID, ".ready")); err != nil {
		t.Fatal("undelivered snapshot removed", err)
	}
	assertProduction(t, f, 1)
	status, err := r.Store.StagingStatus(context.Background())
	if err != nil || status.Copies != 1 || status.ErrorCode != "staging_limit" {
		t.Fatal(status, err)
	}
}
func TestStagingBytesLimitAndGrowthAreBounded(t *testing.T) {
	for _, grow := range []bool{false, true} {
		t.Run(map[bool]string{false: "preflight", true: "during-copy"}[grow], func(t *testing.T) {
			r, f, _ := backupFixture(t)
			r.Limits = StagingLimits{128 << 20, 16}
			big := filepath.Join(r.dataPath("vault", "vault-data"), "large")
			write := func() {
				file, err := os.Create(big)
				if err != nil {
					t.Fatal(err)
				}
				if err = file.Truncate(70 << 20); err != nil {
					t.Fatal(err)
				}
				file.Close()
			}
			if grow {
				r.backupHook = func(phase string) error {
					if phase == "prepared" {
						write()
					}
					return nil
				}
			} else {
				write()
			}
			op := enqueueBackup(t, r, "bounded")
			runEngine(t, r)
			waitBackup(t, r, op, "failed")
			v, _ := r.Store.LocalBackup(context.Background(), op.ID)
			if v.ErrorCode != "backup_insufficient_space" {
				t.Fatal(v)
			}
			entries, err := os.ReadDir(r.staging())
			if err != nil || len(entries) != 0 {
				t.Fatal("partial data retained", entries, err)
			}
			c, err := f.Inspect(context.Background(), "")
			if err != nil || !c.State.Running {
				t.Fatal("vault not running", err)
			}
		})
	}
}
func fullyDeliveredFixture(t *testing.T, r *Runtime, b state.Operation) {
	t.Helper()
	ctx := context.Background()
	d := spec.BackupDestination{APIVersion: spec.APIVersion, Kind: spec.KindBackupDestination, Metadata: spec.Metadata{ID: "backup-b"}, Spec: spec.BackupDestinationSpec{URL: "https://example.test/vault", CACertSecret: "ca", UsernameSecret: "user", PasswordSecret: "pass", RepositoryKeySecret: "key"}}
	raw, _ := json.Marshal(d)
	op, err := r.Store.Accept(ctx, "destination", 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	finish := func(op state.Operation) {
		for _, action := range []store.ExecutionAction{store.Claim, store.Intent, store.StepDone, store.Finish} {
			op, err = r.Store.Move(ctx, op.ID, op.Revision, action, strings.Repeat("a", 64), "fixture", "", time.Time{})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	finish(op)
	op, err = r.Store.AcceptDelivery(ctx, "deliver", "backup-b", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	op, err = r.Store.Move(ctx, op.ID, 0, store.Claim, strings.Repeat("a", 64), "fixture", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Store.SetDelivery(ctx, op.ID, "completed", strings.Repeat("b", 64), ""); err != nil {
		t.Fatal(err)
	}
	for _, action := range []store.ExecutionAction{store.Intent, store.StepDone, store.Finish} {
		op, err = r.Store.Move(ctx, op.ID, op.Revision, action, strings.Repeat("a", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = r.Store.AutomationTick(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
}
func TestStagingGCSIGKILLAfterDeletion(t *testing.T) {
	ctx := context.Background()
	r, _, b := restoreFixture(t)
	fullyDeliveredFixture(t, r, b)
	root := r.Root
	r.Store.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStagingGCCrashHelper$")
	cmd.Env = append(os.Environ(), "UNION_GC_CRASH_ROOT="+root)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(exit.Error(), "killed") {
		t.Fatalf("helper: %v %s", err, output)
	}
	s, err := store.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pending, err := s.PendingStagingGC(ctx)
	if err != nil || pending != b.ID {
		t.Fatal(pending, err)
	}
	rr, err := New(ctx, s, &fakeDocker{}, root)
	if err != nil {
		t.Fatal(err)
	}
	rr.Limits = StagingLimits{128 << 20, 1}
	if _, err = rr.ensureStaging(ctx, 1); err != nil {
		t.Fatal(err)
	}
	v, err := s.LocalBackup(ctx, b.ID)
	if err != nil || v.StagingReady || v.StagingState != "deleted" {
		t.Fatal(v, err)
	}
	if _, err = os.Stat(rr.backupPath(b.ID, ".ready")); !os.IsNotExist(err) {
		t.Fatal("snapshot recreated", err)
	}
}
func TestStagingGCCrashHelper(t *testing.T) {
	root := os.Getenv("UNION_GC_CRASH_ROOT")
	if root == "" {
		t.Skip("subprocess only")
	}
	ctx := context.Background()
	s, err := store.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := New(ctx, s, &fakeDocker{}, root)
	if err != nil {
		t.Fatal(err)
	}
	r.Limits = StagingLimits{128 << 20, 1}
	id, err := s.ClaimStagingGC(ctx)
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	if err = r.cleanBackup(id); err != nil {
		t.Fatal(err)
	}
	syscall.Kill(os.Getpid(), syscall.SIGKILL)
}
func TestStagingCountsUntrackedFilesAndRejectsSymlinks(t *testing.T) {
	r, _, _ := backupFixture(t)
	stray := filepath.Join(r.staging(), "op-unknown.ready")
	os.Mkdir(stray, 0700)
	file, err := os.Create(filepath.Join(stray, "large"))
	if err != nil {
		t.Fatal(err)
	}
	file.Truncate(70 << 20)
	file.Close()
	r.Limits = StagingLimits{128 << 20, 16}
	if _, err = r.ensureStaging(context.Background(), 1); err == nil {
		t.Fatal("untracked bytes ignored")
	}
	if _, err = os.Stat(stray); err != nil {
		t.Fatal("untracked directory deleted")
	}
	os.RemoveAll(stray)
	os.Symlink(t.TempDir(), stray)
	if _, err = r.stagingUsage(context.Background()); !errors.Is(err, backup.ErrUnsafe) {
		t.Fatal(err)
	}
}
