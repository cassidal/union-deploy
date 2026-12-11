package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
)

func TestOperatorStatusPreservesLastSuccessAndFailedRestore(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	b := readyBackupFixture(t, s)
	first, err := s.AcceptRestore(ctx, "verify-first", "vault", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, first)
	if _, err = s.db.Exec("UPDATE local_restores SET phase='verified' WHERE operation_id=?", first.ID); err != nil {
		t.Fatal(err)
	}
	second, err := s.AcceptRestore(ctx, "verify-second", "vault", 1, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Advance(ctx, second.ID, second.Revision, state.Failed, "check", "restore_health_failed"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE local_restores SET phase='failed',error_code='restore_health_failed' WHERE operation_id=?", second.ID); err != nil {
		t.Fatal(err)
	}
	latest, err := s.LatestRestoreCheck(ctx, "vault", false)
	if err != nil || latest.OperationID != second.ID || latest.Status != state.Failed || latest.ErrorCode != "restore_health_failed" {
		t.Fatalf("latest: %+v %v", latest, err)
	}
	verified, err := s.LatestRestoreCheck(ctx, "vault", true)
	if err != nil || verified.OperationID != first.ID || verified.BackupOperationID != b.ID || verified.VerificationScope != "integrity_sqlite_isolated_health" {
		t.Fatalf("verified: %+v %v", verified, err)
	}
	op, err := s.LatestOperation(ctx, vaultRef)
	if err != nil || op.ID != second.ID || op.NextAction == "" {
		t.Fatalf("op: %+v %v", op, err)
	}
	// A recorded phase alone is not a successful completed verification.
	if _, err = s.db.Exec("UPDATE local_restores SET phase='verified' WHERE operation_id=?", second.ID); err != nil {
		t.Fatal(err)
	}
	verified, err = s.LatestRestoreCheck(ctx, "vault", true)
	if err != nil || verified.OperationID != first.ID {
		t.Fatal(verified, err)
	}
}

func TestActiveOperationsBoundedAndTargeted(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	for i := range 52 {
		raw := resourceDocument(t)
		var d map[string]any
		json.Unmarshal(raw, &d)
		d["metadata"].(map[string]any)["id"] = fmt.Sprintf("vault-%02d", i)
		raw, _ = json.Marshal(d)
		if _, err := s.Accept(ctx, fmt.Sprintf("request-%d", i), 0, raw); err != nil {
			t.Fatal(err)
		}
	}
	ops, more, err := s.ActiveOperations(ctx, nil)
	if err != nil || !more || len(ops) != 50 {
		t.Fatal(len(ops), more, err)
	}
	ref := state.ResourceRef{Kind: spec.KindNepod, ID: "vault-51"}
	ops, more, err = s.ActiveOperations(ctx, &ref)
	if err != nil || more || len(ops) != 1 || ops[0].Resource != ref {
		t.Fatal(ops, more, err)
	}
	if _, err = s.db.Exec("UPDATE operation_execution SET phase='waiting_driver' WHERE operation_id=?", ops[0].ID); err != nil {
		t.Fatal(err)
	}
	op, err := s.LatestOperation(ctx, ref)
	if err != nil || !strings.Contains(op.NextAction, "runtime") {
		t.Fatal(op, err)
	}
}

func TestProtectionReportsEachDestinationAndLateDelivery(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	b, d := deliveryFixture(t, s)
	settleDelivery(t, s, d, "")
	var policy map[string]any
	json.Unmarshal(resourceDocument(t), &policy)
	policy["spec"].(map[string]any)["backup"].(map[string]any)["destinations"] = []string{"backup-b", "backup-c"}
	raw, _ := json.Marshal(policy)
	op, err := s.Accept(ctx, "policy", 1, raw)
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, op)
	captured := time.Now().Add(-3 * time.Hour)
	if _, err = s.db.Exec("UPDATE local_backups SET captured_at=? WHERE operation_id=?", captured.UnixNano(), b.ID); err != nil {
		t.Fatal(err)
	}
	v, err := s.Protection(ctx, vaultRef, time.Now())
	if err != nil || len(v) != 2 {
		t.Fatal(v, err)
	}
	if v[0].Fresh || v[0].AgeSeconds == nil || *v[0].AgeSeconds < 10800 || v[0].SnapshotID == "" || v[0].DeliveredAt == nil || !v[0].DeliveredAt.After(captured) {
		t.Fatalf("old data presented as fresh: %+v", v[0])
	}
	if v[1].ErrorCode != "no_remote_backup" || v[1].CapturedAt != nil || v[1].SnapshotID != "" {
		t.Fatalf("missing C hidden: %+v", v[1])
	}
	// Changing a destination generation invalidates old protection evidence.
	dest, err := s.Accept(ctx, "destination-v2", 1, destinationDocument("backup-b"))
	if err != nil {
		t.Fatal(err)
	}
	finishFixture(t, s, dest)
	v, err = s.Protection(ctx, vaultRef, time.Now())
	if err != nil || v[0].CapturedAt != nil || v[0].Delivery != nil {
		t.Fatal(v, err)
	}
}
