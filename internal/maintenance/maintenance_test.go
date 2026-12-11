package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/process"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/repository"
)

func retentionFixture() (MaintenanceRequest, []remote.Snapshot) {
	q := MaintenanceRequest{ID: "vault", RepositoryID: strings.Repeat("f", 64), Owner: strings.Repeat("a", 32), NepodID: "vault", KeepLast: 1, Password: "fixture-key"}
	snapshots := []remote.Snapshot{}
	for i := 0; i < 4; i++ {
		snapshots = append(snapshots, remote.Snapshot{ID: strings.Repeat(string(rune('a'+i)), 64), Time: time.Unix(int64(i+1), 0), Hostname: q.Owner, Tags: []string{"union-nepod:vault", "union-owner:" + q.Owner}})
	}
	return q, snapshots
}
func TestRetentionScopePinsAndChangedPlan(t *testing.T) {
	q, s := retentionFixture()
	q.Keep = []string{s[0].ID}
	s[1].Tags = nil // legacy copies are never automatically removed
	p, err := PlanRetention(s, q)
	if err != nil || len(p.Keep) != 2 || len(p.Forget) != 1 || p.Forget[0] != s[2].ID {
		t.Fatal(p, err)
	}
	old := p.Digest
	s = append(s, remote.Snapshot{ID: strings.Repeat("e", 64), Time: time.Now(), Hostname: q.Owner, Tags: s[0].Tags})
	p, err = PlanRetention(s, q)
	if err != nil || p.Digest == old {
		t.Fatal("stale plan matched", err)
	}
	q.KeepLast = 0
	if _, err = PlanRetention(s, q); err == nil {
		t.Fatal("zero retention accepted")
	}
	q.KeepLast = 1
	q.Keep = []string{s[1].ID}
	if _, err = PlanRetention(s, q); err == nil {
		t.Fatal("foreign pin silently ignored")
	}
}

type maintenanceRunner struct {
	snapshots []remote.Snapshot
	calls     []string
	locked    bool
	repo      string
}

func (r *maintenanceRunner) RunCommand(ctx context.Context, c process.Command) (process.Result, error) {
	args := strings.Join(c.Args, " ")
	r.calls = append(r.calls, args)
	if strings.Contains(args, "--no-lock") || strings.Contains(args, "unlock") || strings.Contains(args, "fixture-key") {
		return process.Result{}, errors.New("unsafe invocation")
	}
	var value any
	switch {
	case args == "version":
		return process.Result{Stdout: []byte("restic 0.19.1 test")}, nil
	case strings.HasSuffix(args, "cat config"):
		value = map[string]any{"id": r.repo, "version": 2}
	case strings.HasSuffix(args, "snapshots"):
		value = r.snapshots
	case strings.HasSuffix(args, "check") && r.locked:
		return process.Result{}, errors.New("exclusive lock unavailable")
	default:
		return process.Result{}, nil
	}
	raw, _ := json.Marshal(value)
	return process.Result{Stdout: raw}, nil
}
func TestMaintainRechecksPlanAndNeverDeletesDuringUpload(t *testing.T) {
	q, s := retentionFixture()
	q.StateDir = t.TempDir()
	os.Chmod(q.StateDir, 0700)
	data := filepath.Join(q.StateDir, "repositories", "vault", "data")
	os.MkdirAll(filepath.Join(data, "vault"), 0700)
	os.WriteFile(filepath.Join(data, repository.GateFile), nil, 0600)
	r := &maintenanceRunner{snapshots: s, repo: q.RepositoryID}
	p, err := Maintain(context.Background(), q, "restic", r)
	if err != nil {
		t.Fatal(err)
	}
	q.ConfirmPlan = p.Digest
	r.locked = true
	r.calls = nil
	if _, err = Maintain(context.Background(), q, "restic", r); err == nil {
		t.Fatal("ignored upload lock")
	}
	for _, c := range r.calls {
		if strings.Contains(c, "forget") || strings.Contains(c, "prune") {
			t.Fatal(c)
		}
	}
	r.locked = false
	r.calls = nil
	p, err = Maintain(context.Background(), q, "restic", r)
	if err != nil || !p.Completed {
		t.Fatal(p, err)
	}
	if !strings.Contains(strings.Join(r.calls, "\n"), "forget") || !strings.HasSuffix(r.calls[len(r.calls)-1], "prune") {
		t.Fatal(r.calls)
	}
	r.snapshots = s[:3]
	r.calls = nil
	if _, err = Maintain(context.Background(), q, "restic", r); err == nil {
		t.Fatal("accepted stale plan")
	}
	for _, c := range r.calls {
		if strings.Contains(c, "forget") || strings.Contains(c, "prune") {
			t.Fatal(c)
		}
	}
}
