package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func statusResponse(v api.StatusResult) api.Response {
	b, _ := json.Marshal(v)
	return api.Response{APIVersion: api.Version, Result: b}
}

func TestFleetPartialFailurePaginationAndConcurrency(t *testing.T) {
	inv := inventory.Inventory{}
	for i := range 9 {
		inv.Hosts = append(inv.Hosts, inventory.Host{Name: fmt.Sprintf("host-%d", i), Address: "127.0.0.1"})
	}
	var active, peak atomic.Int32
	release := make(chan struct{})
	call := func(ctx context.Context, h inventory.Host, r api.Request) (api.Response, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		if n == 4 {
			select {
			case <-release:
			default:
				close(release)
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
			return api.Response{}, ctx.Err()
		}
		if h.Name == "host-1" {
			return api.Response{}, errors.New("private key or raw SSH diagnostics must not appear")
		}
		v := api.StatusResult{AgentVersion: "test", ObservedAt: time.Now(), Resources: []store.Summary{{Ref: state.ResourceRef{Kind: spec.KindNepod, ID: "vault-a"}}}}
		if r.Cursor == "" {
			v.NextCursor = "Nepod/vault-a"
		} else {
			v.Resources[0].Ref.ID = "vault-b"
		}
		return statusResponse(v), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := collectFleet(ctx, inv, call)
	if peak.Load() != 4 || len(result.Hosts) != 9 {
		t.Fatal(peak.Load(), result)
	}
	for i, h := range result.Hosts {
		if h.Name != inv.Hosts[i].Name {
			t.Fatal("order changed")
		}
		if i == 1 {
			if h.Reachable || h.Complete || h.ErrorCode != "agent_unavailable" || h.NextAction == "" {
				t.Fatal(h)
			}
			continue
		}
		if !h.Reachable || !h.Complete || len(h.Status.Resources) != 2 || h.Status.NextCursor != "" {
			t.Fatal(h)
		}
	}
	b, _ := json.Marshal(result)
	if bytes.Contains(b, []byte("private key")) {
		t.Fatal("raw transport error leaked")
	}
}

func TestFleetRejectsNonAdvancingPagesAndKeepsPartialResult(t *testing.T) {
	n := 0
	result := collectHost(context.Background(), inventory.Host{Name: "a"}, func(context.Context, inventory.Host, api.Request) (api.Response, error) {
		n++
		return statusResponse(api.StatusResult{ObservedAt: time.Now(), NextCursor: "Nepod/vault"}), nil
	})
	if n != 2 || !result.Reachable || result.Complete || result.ErrorCode != "invalid_status_cursor" || result.Status == nil {
		t.Fatal(result, n)
	}
	result = collectHost(context.Background(), inventory.Host{Name: "a"}, func(context.Context, inventory.Host, api.Request) (api.Response, error) {
		return api.Failure("", api.Internal), nil
	})
	if !result.Reachable || result.Complete || result.ErrorCode != "internal" {
		t.Fatal(result)
	}
}

func TestTextStatusSeparatesHealthProtectionAndRestore(t *testing.T) {
	now := time.Now().UTC()
	captured := now.Add(-3 * time.Hour)
	seconds := int64(10800)
	v := api.StatusResult{AgentVersion: "test\x1b[2J", ObservedAt: now, RuntimeEnabled: true, Resources: []store.Summary{{
		Ref: state.ResourceRef{Kind: spec.KindNepod, ID: "vault"}, Generation: 3, AppliedGeneration: 2,
		Runtime:         &store.RuntimeObservation{Generation: 2, State: "running", Health: "healthy", ObservedAt: now.Add(-2 * time.Minute)},
		ProtectionState: "partial", Protection: []store.Protection{{DestinationID: "b", ErrorCode: "no_remote_backup"}, {DestinationID: "c", CapturedAt: &captured, DeliveredAt: &now, AgeSeconds: &seconds, ErrorCode: "backup_stale"}},
		LastRestoreCheck:    &store.RestoreCheck{OperationID: "restore-new", Status: state.Failed, Phase: "failed", ErrorCode: "restore_health_failed"},
		LastVerifiedRestore: &store.RestoreCheck{OperationID: "restore-old", Status: state.Completed, Phase: "verified", VerificationScope: "integrity_sqlite_isolated_health"},
	}}}
	var out bytes.Buffer
	if err := renderStatus(&out, v); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, s := range []string{"accepted=3 applied=2", "container=running health=healthy", "(stale)", "Backups: partial", "no_remote_backup", "dataAge=3h0m0s", "Last restore check: failed", "Previous verified restore: completed", "integrity_sqlite_isolated_health"} {
		if !strings.Contains(text, s) {
			t.Fatalf("missing %q: %s", s, text)
		}
	}
	if strings.Contains(text, "\x1b") {
		t.Fatal("terminal injection")
	}
}

func TestStatusFlagsAndUnavailableJSON(t *testing.T) {
	for _, args := range [][]string{{"status", "--all", "--socket", "/tmp/a"}, {"status", "--all", "--kind", "Nepod", "--id", "vault"}, {"status", "--all", "--cursor", "Nepod/a"}, {"status", "--socket", "/tmp/a", "--format", "xml"}} {
		var b bytes.Buffer
		if Run("union", args, strings.NewReader(""), &b, &b) != 2 {
			t.Fatal(args, b.String())
		}
	}
	var out, diag bytes.Buffer
	code := Run("union", []string{"status", "--socket", "/tmp/union-missing-stage11.sock", "--format", "json"}, nil, &out, &diag)
	var response api.Response
	if code != 1 || json.Unmarshal(out.Bytes(), &response) != nil || response.Error == nil || response.Error.Code != api.Unavailable {
		t.Fatal(code, out.String(), diag.String())
	}
}
