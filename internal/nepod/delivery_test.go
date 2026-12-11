package nepod

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"uniondeploy/internal/process"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/repository"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func testRestic(t *testing.T) string {
	t.Helper()
	path, _ := filepath.Abs("../../bin/tools/restic-" + runtime.GOOS + "_" + runtime.GOARCH)
	if _, err := os.Stat(path); err != nil {
		t.Skip("pinned restic test binary not installed")
	}
	return path
}
func attachRemote(t *testing.T, r *Runtime) {
	t.Helper()
	manager := process.New(100 * time.Millisecond)
	t.Cleanup(func() { manager.Shutdown(context.Background()) })
	r.Remote = &remote.Client{Root: r.Root, Executable: testRestic(t), Secrets: secrets.Checker{Directory: filepath.Join(r.Root, "secrets")}, Runner: manager}
	os.MkdirAll(r.Remote.Secrets.Directory, 0700)
}
func receiverFixture(t *testing.T, r *Runtime, id string) (*httptest.Server, state.Operation) {
	t.Helper()
	root := t.TempDir()
	data := filepath.Join(root, "data")
	os.Mkdir(data, 0700)
	password, _ := bcrypt.GenerateFromPassword([]byte("fixture-http-password"), bcrypt.MinCost)
	auth := filepath.Join(root, "auth")
	os.WriteFile(auth, append([]byte("writer:"), password...), 0600)
	h, err := repository.Handler("vault", data, auth, 100<<20)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(h)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	server.StartTLS()
	t.Cleanup(server.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for key, value := range map[string][]byte{"ca": cert, "username": []byte("writer"), "password": []byte("fixture-http-password"), "key": []byte("encryption-key-" + id)} {
		if err = os.WriteFile(filepath.Join(r.Remote.Secrets.Directory, id+"-"+key), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	d := spec.BackupDestination{APIVersion: spec.APIVersion, Kind: spec.KindBackupDestination, Metadata: spec.Metadata{ID: id}, Spec: spec.BackupDestinationSpec{URL: server.URL + "/vault", CACertSecret: id + "-ca", UsernameSecret: id + "-username", PasswordSecret: id + "-password", RepositoryKeySecret: id + "-key"}}
	raw, _ := json.Marshal(d)
	op, err := r.Store.Accept(context.Background(), "apply-"+id, 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	return server, op
}
func waitRemote(t *testing.T, r *Runtime, id string, status state.OperationStatus) {
	t.Helper()
	deadline := time.Now().Add(50 * time.Second)
	for time.Now().Before(deadline) {
		op, err := r.Store.Operation(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if op.Status == status {
			return
		}
		e, _ := r.Store.Execution(context.Background(), id)
		if e.Phase == "blocked" || op.Status == state.Failed && status != state.Failed {
			t.Fatalf("unexpected operation: %+v %+v", op, e)
		}
		time.Sleep(20 * time.Millisecond)
	}
	v, _ := r.Store.OperationView(context.Background(), id)
	t.Fatalf("timed out: %+v", v)
}
func TestRealDeliveriesAreIndependentAndRemoteRestore(t *testing.T) {
	testRestic(t)
	r, f, backupOp := restoreFixture(t)
	attachRemote(t, r)
	ctx := context.Background()
	b, bApply := receiverFixture(t, r, "backup-b")
	_, cApply := receiverFixture(t, r, "backup-c")
	runEngine(t, r)
	waitRemote(t, r, bApply.ID, state.Completed)
	waitRemote(t, r, cApply.ID, state.Completed)
	b.Close()
	failed, err := r.Store.AcceptDelivery(ctx, "delivery-b", "backup-b", 1, backupOp.ID)
	if err != nil {
		t.Fatal(err)
	}
	delivered, err := r.Store.AcceptDelivery(ctx, "delivery-c", "backup-c", 1, backupOp.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitRemote(t, r, failed.ID, state.Failed)
	waitRemote(t, r, delivered.ID, state.Completed)
	v, err := r.Store.Delivery(ctx, delivered.ID)
	if err != nil || v.SnapshotID == "" {
		t.Fatal(v, err)
	}
	retry, err := r.Store.AcceptDelivery(ctx, "retry-c", "backup-c", 1, backupOp.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitRemote(t, r, retry.ID, state.Completed)
	repeated, _ := r.Store.Delivery(ctx, retry.ID)
	if repeated.SnapshotID != v.SnapshotID {
		t.Fatal("duplicate snapshot on retry")
	}
	// The remote path must work even when the local staging bytes are gone.
	os.RemoveAll(r.backupPath(backupOp.ID, ".ready"))
	restored, err := r.Store.AcceptRemoteRestore(ctx, "remote-restore", "vault", 1, store.RemoteRestoreSource{DestinationID: "backup-c", Generation: 1, SnapshotID: v.SnapshotID})
	if err != nil {
		t.Fatal(err)
	}
	waitRemote(t, r, restored.ID, state.Completed)
	data, err := os.ReadFile(filepath.Join(r.restorePath(restored.ID), "data", "attachments", "blob"))
	if err != nil || string(data) != "attachment-bytes" {
		t.Fatal(err)
	}
	assertProduction(t, f, 1)
}
func TestDeliverySIGKILLAfterUploadRecoversSameSnapshot(t *testing.T) {
	testRestic(t)
	r, _, b := restoreFixture(t)
	attachRemote(t, r)
	_, apply := receiverFixture(t, r, "backup-b")
	engine := runEngine(t, r)
	waitRemote(t, r, apply.ID, state.Completed)
	engine.Stop()
	engine.Wait()
	op, err := r.Store.AcceptDelivery(context.Background(), "crash-delivery", "backup-b", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	root := r.Root
	r.Store.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDeliveryCrashHelper$")
	cmd.Env = append(os.Environ(), "UNION_DELIVERY_CRASH_ROOT="+root, "UNION_DELIVERY_RESTIC="+testRestic(t))
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(exit.Error(), "killed") {
		t.Fatalf("helper: %v %s", err, output)
	}
	s, err := store.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	restored, err := New(context.Background(), s, &fakeDocker{}, root)
	if err != nil {
		t.Fatal(err)
	}
	attachRemote(t, restored)
	runEngine(t, restored)
	waitRemote(t, restored, op.ID, state.Completed)
	v, err := s.Delivery(context.Background(), op.ID)
	if err != nil || v.SnapshotID == "" {
		t.Fatal(v, err)
	}
	session, err := restored.openDestination(context.Background(), "backup-b", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	tag := "union:" + restored.Owner + ":" + b.ID + ":backup-b:1"
	snapshots, err := session.Snapshots(context.Background(), tag)
	if err != nil || len(snapshots) != 1 || snapshots[0].ID != v.SnapshotID {
		t.Fatal("upload replayed", snapshots, err)
	}
}
func TestDeliveryCrashHelper(t *testing.T) {
	root := os.Getenv("UNION_DELIVERY_CRASH_ROOT")
	if root == "" {
		t.Skip("subprocess only")
	}
	s, err := store.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := New(context.Background(), s, &fakeDocker{}, root)
	if err != nil {
		t.Fatal(err)
	}
	manager := process.New(100 * time.Millisecond)
	defer manager.Shutdown(context.Background())
	r.Remote = &remote.Client{Root: root, Executable: os.Getenv("UNION_DELIVERY_RESTIC"), Secrets: secrets.Checker{Directory: filepath.Join(root, "secrets")}, Runner: manager}
	r.deliveryHook = func(phase string) error { syscall.Kill(os.Getpid(), syscall.SIGKILL); return nil }
	runEngine(t, r)
	time.Sleep(40 * time.Second)
	t.Fatal("crash hook not reached")
}
