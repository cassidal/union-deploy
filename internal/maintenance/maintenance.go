package maintenance

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"uniondeploy/internal/backup"
	"uniondeploy/internal/privatefs"
	"uniondeploy/internal/process"
	"uniondeploy/internal/remote"
	"uniondeploy/internal/repository"
	"uniondeploy/internal/spec"
)

var ErrMaintenance = errors.New("repository_maintenance_failed_or_locked")

type MaintenanceRequest struct {
	StateDir     string   `json:"stateDir"`
	ID           string   `json:"id"`
	RepositoryID string   `json:"repositoryID"`
	Owner        string   `json:"owner"`
	NepodID      string   `json:"nepodID"`
	Password     string   `json:"password"`
	KeepLast     int      `json:"keepLast"`
	Keep         []string `json:"keep,omitempty"`
	ConfirmPlan  string   `json:"confirmPlan,omitempty"`
}
type MaintenancePlan struct {
	RepositoryID string   `json:"repositoryID"`
	Owner        string   `json:"owner"`
	NepodID      string   `json:"nepodID"`
	KeepLast     int      `json:"keepLast"`
	Keep         []string `json:"keep"`
	Forget       []string `json:"forget"`
	Digest       string   `json:"digest"`
	Completed    bool     `json:"completed"`
	FreeBytes    int64    `json:"freeBytes"`
}

func PlanRetention(snapshots []remote.Snapshot, q MaintenanceRequest) (MaintenancePlan, error) {
	p := MaintenancePlan{RepositoryID: q.RepositoryID, Owner: q.Owner, NepodID: q.NepodID, KeepLast: q.KeepLast, Keep: []string{}, Forget: []string{}}
	if q.KeepLast < 1 || q.KeepLast > 10000 || !spec.ValidSHA256(q.RepositoryID) || (len(q.Owner) != 32 || !spec.ValidSHA256(q.Owner+q.Owner)) || spec.ValidateID(q.NepodID) != nil {
		return p, ErrMaintenance
	}
	keep := map[string]bool{}
	for _, id := range q.Keep {
		if !spec.ValidSHA256(id) || keep[id] {
			return p, ErrMaintenance
		}
		keep[id] = true
	}
	selected := []remote.Snapshot{}
	seen := map[string]bool{}
	for _, s := range snapshots {
		if !spec.ValidSHA256(s.ID) || s.Time.IsZero() || seen[s.ID] {
			return p, ErrMaintenance
		}
		seen[s.ID] = true
		tags := map[string]bool{}
		for _, t := range s.Tags {
			tags[t] = true
		}
		if s.Hostname == q.Owner && tags["union-nepod:"+q.NepodID] && tags["union-owner:"+q.Owner] {
			selected = append(selected, s)
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Time.Equal(selected[j].Time) {
			return selected[i].ID < selected[j].ID
		}
		return selected[i].Time.After(selected[j].Time)
	})
	matched := map[string]bool{}
	for i, s := range selected {
		matched[s.ID] = true
		if i < q.KeepLast || keep[s.ID] {
			p.Keep = append(p.Keep, s.ID)
		} else {
			p.Forget = append(p.Forget, s.ID)
		}
	}
	for id := range keep {
		if !matched[id] {
			return p, ErrMaintenance
		}
	}
	if len(p.Keep) == 0 {
		return p, ErrMaintenance
	}
	sort.Strings(p.Keep)
	sort.Strings(p.Forget)
	raw, _ := json.Marshal(p)
	p.Digest = fmt.Sprintf("%x", sha256.Sum256(raw))
	return p, nil
}

// Maintain is reachable only as an SSH/local administrative command. The HTTPS
// receiver never invokes it and never gains delete rights or a repository key.
func Maintain(ctx context.Context, q MaintenanceRequest, executable string, runner remote.Runner) (p MaintenancePlan, err error) {
	if spec.ValidateRepositoryID(q.ID) != nil || !filepath.IsAbs(q.StateDir) || filepath.Clean(q.StateDir) != q.StateDir || len(q.Password) == 0 || len(q.Password) > 65536 || strings.ContainsAny(q.Password, "\x00\r\n") || q.ConfirmPlan != "" && !spec.ValidSHA256(q.ConfirmPlan) {
		return p, ErrMaintenance
	}
	// All paths are private and generated from validated IDs, never a caller's
	// arbitrary repository path. No state.db connection or agent shutdown needed.
	base := q.StateDir
	for _, part := range []string{"", "repositories", q.ID, "data", q.ID} {
		if part != "" {
			base = filepath.Join(base, part)
		}
		if privatefs.CheckPath(base, true) != nil {
			return p, ErrMaintenance
		}
	}
	data := filepath.Dir(base)
	lock, err := repository.LockMaintenance(data)
	if err != nil {
		return p, err
	}
	defer lock.Close()
	// Change epoch BEFORE destructive work. SIGKILL releases the gate and a new
	// receiver request rebuilds quota even if the process never executes defers.
	if q.ConfirmPlan != "" {
		var token [32]byte
		if _, err = rand.Read(token[:]); err != nil {
			return p, ErrMaintenance
		}
		if err = lock.Truncate(0); err != nil {
			return p, ErrMaintenance
		}
		if _, err = lock.Write([]byte(hex.EncodeToString(token[:]))); err != nil {
			return p, ErrMaintenance
		}
		if err = lock.Sync(); err != nil {
			return p, ErrMaintenance
		}
	}
	work, err := os.MkdirTemp(q.StateDir, "maintenance-")
	if err != nil {
		return p, ErrMaintenance
	}
	defer os.RemoveAll(work)
	run := func(args ...string) ([]byte, error) {
		all := append([]string{"--repo", base, "--no-cache", "--json"}, args...)
		result, e := runner.RunCommand(ctx, process.Command{Executable: executable, Args: all, Environment: []string{"RESTIC_PASSWORD=" + q.Password, "HOME=" + work, "TMPDIR=" + work}, OutputLimit: 8 << 20})
		if e != nil || result.Truncated {
			return nil, ErrMaintenance
		}
		return result.Stdout, nil
	}
	v, e := runner.RunCommand(ctx, process.Command{Executable: executable, Args: []string{"version"}})
	if e != nil || !strings.HasPrefix(string(v.Stdout), "restic "+remote.Version+" ") {
		return p, remote.ErrVersion
	}
	raw, err := run("cat", "config")
	if err != nil {
		return p, err
	}
	var config struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	if json.Unmarshal(raw, &config) != nil || config.ID != q.RepositoryID || config.Version != 2 {
		return p, ErrMaintenance
	}
	raw, err = run("snapshots")
	if err != nil {
		return p, err
	}
	var snapshots []remote.Snapshot
	if json.Unmarshal(raw, &snapshots) != nil || len(snapshots) > 10000 {
		return p, ErrMaintenance
	}
	p, err = PlanRetention(snapshots, q)
	if err != nil {
		return p, err
	}
	p.FreeBytes, _ = backup.Available(data)
	if q.ConfirmPlan == "" {
		return p, nil
	}
	if q.ConfirmPlan != p.Digest {
		return p, errors.New("repository_maintenance_plan_changed")
	}
	// Restic's exclusive locks reject an upload that began before the gate.
	// Never use --no-lock or unlock: stale locks require operator investigation.
	if _, err = run("check"); err != nil {
		return p, err
	}
	if len(p.Forget) > 0 {
		args := append([]string{"forget"}, p.Forget...)
		if _, err = run(args...); err != nil {
			return p, err
		}
	}
	if _, err = run("prune"); err != nil {
		return p, err
	}
	p.Completed = true
	p.FreeBytes, _ = backup.Available(data)
	return p, nil
}
