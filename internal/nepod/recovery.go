package nepod

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/docker"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/process"
	"uniondeploy/internal/recovery"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
)

type RecoveryResult struct {
	DataDir     string `json:"dataDir,omitempty"`
	NepodID     string `json:"nepodID"`
	SnapshotID  string `json:"snapshotID"`
	ImageID     string `json:"imageID"`
	ContainerID string `json:"containerID"`
	WorkDir     string `json:"workDir"`
	Verified    bool   `json:"verified"`
}

// RecoverySession needs only the kit, never the original agent database.
func RecoverySession(ctx context.Context, k recovery.Kit, id, work, restic string) (*remote.Session, error) {
	for _, d := range k.Destinations {
		if d.ID != id {
			continue
		}
		dir := filepath.Join(work, "credentials")
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, recovery.ErrKit
		}
		for ref, value := range d.Secrets {
			if spec.ValidateID(ref) != nil {
				return nil, recovery.ErrKit
			}
			if err := os.WriteFile(filepath.Join(dir, ref), []byte(value), 0600); err != nil {
				return nil, recovery.ErrKit
			}
		}
		defer os.RemoveAll(dir)
		client := remote.Client{Root: work, Executable: restic, Secrets: secrets.Checker{Directory: dir}, Runner: process.New(200 * time.Millisecond)}
		session, err := client.Open(ctx, d.Spec)
		if err != nil {
			return nil, err
		}
		actual, err := session.Repository(ctx, false)
		if err != nil || actual != d.RepositoryID {
			session.Close()
			return nil, recovery.ErrKit
		}
		return session, nil
	}
	return nil, recovery.ErrKit
}
func RecoverOffline(ctx context.Context, k recovery.Kit, destination, snapshot, work, restic string, engine docker.Engine) (result RecoveryResult, err error) {
	if !spec.ValidSHA256(snapshot) || !filepath.IsAbs(work) || filepath.Clean(work) != work || privatefs.CheckPath(filepath.Dir(work), true) != nil {
		return result, recovery.ErrKit
	}
	if err = os.Mkdir(work, 0700); err != nil {
		return result, recovery.ErrKit
	}
	archiver, ok := engine.(docker.ImageArchive)
	if !ok {
		return result, recovery.ErrKit
	}
	session, err := RecoverySession(ctx, k, destination, work, restic)
	if err != nil {
		return result, err
	}
	defer session.Close()
	snapshots, err := session.Snapshots(ctx, "union-nepod:"+k.NepodID+",union-owner:"+k.Owner)
	if err != nil {
		return result, err
	}
	found := false
	for _, s := range snapshots {
		if s.ID == snapshot && s.Hostname == k.Owner {
			found = true
		}
	}
	if !found {
		return result, recovery.ErrKit
	}
	source := filepath.Join(work, "snapshot")
	if err = session.Fetch(ctx, snapshot, source); err != nil {
		return result, err
	}
	m, err := backup.ReadManifest(filepath.Join(source, "manifest.json"))
	if err != nil {
		return result, err
	}
	if (m.Version != "union-backup/v2" && m.Version != backup.VolumeManifest) || m.NepodID != k.NepodID {
		return result, recovery.ErrKit
	}
	if err = backup.VerifyRecovery(ctx, source, m); err != nil {
		return result, err
	}
	doc, err := spec.DecodeJSON(m.Document)
	if err != nil {
		return result, recovery.ErrKit
	}
	n := doc.(*spec.Nepod)
	var values map[string]string
	if err = recovery.Read(filepath.Join(source, "recovery", "secrets.json"), &values); err != nil {
		return result, err
	}
	refs := spec.CollectReferences(n).Secrets
	if len(values) != len(refs) {
		return result, recovery.ErrKit
	}
	if err = os.Mkdir(filepath.Join(work, "secrets"), 0700); err != nil {
		return result, err
	}
	for _, ref := range refs {
		value, ok := values[ref]
		if !ok || len(value) == 0 || len(value) > secrets.MaxSecretBytes {
			return result, recovery.ErrKit
		}
		if err = os.WriteFile(filepath.Join(work, "secrets", ref), []byte(value), 0600); err != nil {
			return result, err
		}
	}
	if err = os.WriteFile(filepath.Join(work, "nepod.json"), m.Document, 0600); err != nil {
		return result, err
	}
	archive, err := privatefs.File(filepath.Join(source, "recovery", "image.tar"), false)
	if err != nil {
		return result, err
	}
	err = archiver.LoadImage(ctx, archive)
	archive.Close()
	if err != nil {
		return result, err
	}
	actual, err := engine.Image(ctx, m.ImageID)
	if err != nil || actual != m.ImageID {
		return result, recovery.ErrKit
	}
	var random [16]byte
	if _, err = rand.Read(random[:]); err != nil {
		return result, err
	}
	id := hex.EncodeToString(random[:])
	r := Runtime{Root: work, Owner: k.Owner, Docker: engine}
	if err = privatefs.Directory(r.restorePath(id)); err != nil {
		return result, err
	}
	data := filepath.Join(r.restorePath(id), "data")
	free, err := backup.Available(work)
	if err != nil {
		return result, err
	}
	if err = backup.CopyVerified(ctx, filepath.Join(source, "data"), data, m, free-backup.ReserveBytes); err != nil {
		return result, err
	}
	if m.Version == backup.VolumeManifest {
		result = RecoveryResult{NepodID: k.NepodID, SnapshotID: snapshot, ImageID: m.ImageID, WorkDir: work, Verified: true, DataDir: data}
		raw, err := json.Marshal(result)
		if err != nil {
			return result, err
		}
		return result, os.WriteFile(filepath.Join(work, "result.json"), raw, 0600)
	}
	prober, ok := engine.(vaultProber)
	if !ok {
		return result, recovery.ErrKit
	}
	if err = backup.CheckSQLite(ctx, filepath.Join(data, "db.sqlite3")); err != nil {
		return result, err
	}
	// The returned candidate stays isolated and stopped, including on cancellation.
	// On SIGKILL network=none and restart=no still prevent production exposure.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c, e := r.restoreContainer(cleanup, id)
		if e != nil {
			err = errors.Join(err, errors.New("recovery_candidate_cleanup_failed"))
			return
		}
		if c != nil {
			if e = engine.Stop(cleanup, c.ID); e != nil {
				err = errors.Join(err, errors.New("recovery_candidate_cleanup_failed"))
				return
			}
			if err != nil {
				if e = engine.Remove(cleanup, c.ID); e != nil {
					err = errors.Join(err, errors.New("recovery_candidate_cleanup_failed"))
				}
			}
		}
	}()
	if err = engine.Create(ctx, r.restoreConfig(id, m.ImageID)); err != nil {
		return result, err
	}
	c, err := r.restoreContainer(ctx, id)
	if err != nil || c == nil {
		return result, recovery.ErrKit
	}
	if err = engine.Start(ctx, c.ID); err != nil {
		return result, err
	}
	probe, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	for {
		healthy, e := prober.ProbeVault(probe, c.ID)
		if e == nil && healthy {
			break
		}
		select {
		case <-probe.Done():
			return result, errors.New("recovery_probe_failed")
		case <-time.After(time.Second):
		}
	}
	if err = engine.Stop(ctx, c.ID); err != nil {
		return result, err
	}
	if err = backup.CheckSQLite(ctx, filepath.Join(data, "db.sqlite3")); err != nil {
		return result, err
	}
	result = RecoveryResult{NepodID: k.NepodID, SnapshotID: snapshot, ImageID: m.ImageID, ContainerID: c.ID, WorkDir: work, Verified: true}
	raw, _ := json.Marshal(result)
	if err = os.WriteFile(filepath.Join(work, "result.json"), raw, 0600); err != nil {
		return result, err
	}
	return result, nil
}
