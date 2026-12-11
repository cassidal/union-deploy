package api

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

func TestOperatorStatusThroughUnixSocket(t *testing.T) {
	s, socket, _ := setup(t)
	serve(t, s, socket, nil)
	ctx := context.Background()
	n := document(t)
	n.Spec.Container.Environment["DOMAIN"] = "https://secret-canary.example.com"
	raw, _ := json.Marshal(n)
	op, err := s.Accept(ctx, "create", 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-2 * time.Minute)
	if err = s.ObserveRuntime(ctx, "vault", store.RuntimeObservation{Generation: 1, State: "running", Health: "healthy", ObservedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err = s.ObserveStaging(ctx, store.StagingStatus{Bytes: 100, MaxBytes: 100, Copies: 2, MaxCopies: 2, ErrorCode: "staging_full", ObservedAt: at}); err != nil {
		t.Fatal(err)
	}
	check := func(r Request) StatusResult {
		t.Helper()
		response := call(t, socket, r)
		if response.Error != nil {
			t.Fatal(response.Error)
		}
		if strings.Contains(string(response.Result), "secret-canary") || strings.Contains(string(response.Result), "ADMIN_TOKEN") {
			t.Fatal("configuration leaked")
		}
		var v StatusResult
		if err := json.Unmarshal(response.Result, &v); err != nil {
			t.Fatal(err)
		}
		if v.AgentVersion != "test" || v.Staging.ErrorCode != "staging_full" || len(v.Issues) != 1 || len(v.Operations) != 1 || v.Operations[0].ID != op.ID {
			t.Fatalf("incomplete status: %+v", v)
		}
		return v
	}
	list := check(Request{APIVersion: Version, Method: Status})
	one := check(Request{APIVersion: Version, Method: Status, Target: &state.ResourceRef{Kind: spec.KindNepod, ID: "vault"}})
	for _, v := range []*store.Summary{&list.Resources[0], one.Resource} {
		if v.Generation != 1 || v.AppliedGeneration != 0 || v.Runtime.State != "running" || v.Runtime.Health != "healthy" || !v.Runtime.ObservedAt.Equal(at) || v.ProtectionState != "unconfigured" || v.LastRestoreCheck != nil || v.LatestOperation.ID != op.ID {
			t.Fatalf("incorrect resource: %+v", v)
		}
		if len(v.Issues) != 3 {
			t.Fatalf("expected generation, backup and restore warnings: %+v", v.Issues)
		}
	}
}

func TestProtectionClassification(t *testing.T) {
	now := time.Now()
	noCopy := store.Protection{ErrorCode: "no_remote_backup"}
	fresh := store.Protection{CapturedAt: &now, Fresh: true}
	stale := store.Protection{CapturedAt: &now, ErrorCode: "backup_stale"}
	future := store.Protection{CapturedAt: &now, ErrorCode: "clock_skew"}
	cases := []struct {
		items []store.Protection
		want  string
	}{{nil, "unconfigured"}, {[]store.Protection{noCopy, noCopy}, "no_copies"}, {[]store.Protection{noCopy, fresh}, "partial"}, {[]store.Protection{fresh, stale}, "stale"}, {[]store.Protection{fresh, future}, "unknown"}, {[]store.Protection{fresh, fresh}, "protected"}}
	for _, c := range cases {
		if got := protectionState(c.items); got != c.want {
			t.Fatal(got, c.want)
		}
	}
}

func TestStatusByteBudgetKeepsPaginationComplete(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	h := NewHandler(s, nil, "test")
	t.Cleanup(h.finish)
	n := document(t)
	n.Spec.Backup = &spec.BackupPolicy{Method: "stop-and-copy", Every: "30m"}
	for i := range 64 {
		n.Spec.Backup.Destinations = append(n.Spec.Backup.Destinations, fmt.Sprintf("destination-%02d", i))
	}
	for i := range 60 {
		n.Metadata.ID = fmt.Sprintf("vault-%02d", i)
		raw, _ := json.Marshal(n)
		if _, err := s.Accept(ctx, fmt.Sprintf("create-%02d", i), 0, raw); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		v, err := h.status(ctx, Request{APIVersion: Version, Method: Status, Limit: 200, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(v)
		if err != nil || len(b) > 1<<20 {
			t.Fatalf("RPC cannot transport status: %d %v", len(b), err)
		}
		for _, r := range v.Resources {
			if seen[r.Ref.ID] {
				t.Fatal("duplicate resource", r.Ref.ID)
			}
			seen[r.Ref.ID] = true
		}
		pages++
		if v.NextCursor == "" {
			break
		}
		if v.NextCursor == cursor || pages > 10 {
			t.Fatal("cursor did not advance")
		}
		cursor = v.NextCursor
	}
	if len(seen) != 60 || pages < 2 {
		t.Fatal(len(seen), pages)
	}
}
