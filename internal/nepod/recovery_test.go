package nepod

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/recovery"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

type failingArchiver struct{ *fakeDocker }

func (*failingArchiver) SaveImage(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("archive unavailable")
}
func TestArchiveFailureDoesNotStopVault(t *testing.T) {
	r, f, _ := backupFixture(t)
	r.Docker = &failingArchiver{f}
	op := enqueueBackup(t, r, "backup-no-image")
	runEngine(t, r)
	waitBackup(t, r, op, "failed")
	b, _ := r.Store.LocalBackup(context.Background(), op.ID)
	f.mu.Lock()
	defer f.mu.Unlock()
	if b.StopRequested || f.stops != 0 || !f.c.State.Running {
		t.Fatal("asset failure interrupted vault", b, f.stops)
	}
	if _, err := os.Stat(r.backupPath(op.ID, ".partial")); !os.IsNotExist(err) {
		t.Fatal("partial assets retained", err)
	}
}
func TestRecoveryAssetsUseRunningSecretsAndCheckHashes(t *testing.T) {
	r, f, n := backupFixture(t)
	// Capture a running value even when the referenced secret file has rotated.
	n.Spec.Container.Secrets = map[string]string{"ADMIN_TOKEN": "token"}
	f.mu.Lock()
	f.c.Config.Env = append(f.c.Config.Env, "ADMIN_TOKEN=running-value")
	c := f.c
	f.mu.Unlock()
	os.MkdirAll(filepath.Join(r.Root, "secrets"), 0700)
	os.WriteFile(filepath.Join(r.Root, "secrets", "token"), []byte("rotated-value"), 0600)
	os.MkdirAll(r.staging(), 0700)
	entries, err := r.backupAssets(context.Background(), "assets", n, c)
	if err != nil {
		t.Fatal(err)
	}
	root := r.backupPath("assets", ".partial")
	raw, err := os.ReadFile(filepath.Join(root, "recovery", "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]string
	json.Unmarshal(raw, &values)
	if values["token"] != "running-value" {
		t.Fatal("backed up wrong generation of secret")
	}
	m := backup.Manifest{Version: "union-backup/v2", RecoveryEntries: entries}
	if err = backup.VerifyRecovery(context.Background(), root, m); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "recovery", "image.tar"), []byte("tampered archive"), 0600)
	if err = backup.VerifyRecovery(context.Background(), root, m); !errors.Is(err, backup.ErrIntegrity) {
		t.Fatal(err)
	}
}

func TestExportedKitOpensRepositoryWithoutAgentSecrets(t *testing.T) {
	r, _, _ := restoreFixture(t)
	attachRemote(t, r)
	_, op := receiverFixture(t, r, "backup-b")
	runEngine(t, r)
	waitRemote(t, r, op.ID, state.Completed)
	resource, err := r.Store.Resource(context.Background(), state.ResourceRef{Kind: spec.KindNepod, ID: "vault"})
	if err != nil {
		t.Fatal(err)
	}
	doc, err := spec.DecodeJSON(resource.Document)
	if err != nil {
		t.Fatal(err)
	}
	n := doc.(*spec.Nepod)
	n.Spec.Backup = &spec.BackupPolicy{Method: "stop-and-copy", Every: "30m", Destinations: []string{"backup-b"}}
	raw, _ := json.Marshal(n)
	if _, err = r.Store.Accept(context.Background(), "policy", 1, raw); err != nil {
		t.Fatal(err)
	}
	public, private, _ := recovery.Keygen()
	sealed, err := recovery.Export(context.Background(), r.Store, r.Remote.Secrets, "vault", public)
	if err != nil {
		t.Fatal("export", err)
	}
	kit, err := recovery.Open(sealed, public, private)
	if err != nil {
		t.Fatal("open kit", err)
	}
	if err = os.Rename(r.Remote.Secrets.Directory, r.Remote.Secrets.Directory+"-offline"); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	os.Chmod(work, 0700)
	session, err := RecoverySession(context.Background(), kit, "backup-b", work, testRestic(t))
	if err != nil {
		t.Fatal("open repository", err)
	}
	defer session.Close()
	if _, err = session.Snapshots(context.Background(), "union-nepod:vault,union-owner:"+kit.Owner); err != nil {
		t.Fatal("list", err)
	}
}
