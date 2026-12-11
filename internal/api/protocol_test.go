package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/wire"
)

func applyRequest(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile("../../examples/vaultwarden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"apiVersion": Version, "method": "apply", "requestID": "req-1", "expectedGeneration": 0, "resource": r}
}

func TestApplyPreconditions(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(map[string]any)
		code   Code
	}{
		"valid creation":          {func(m map[string]any) {}, ""},
		"missing precondition":    {func(m map[string]any) { delete(m, "expectedGeneration") }, InvalidRequest},
		"null precondition":       {func(m map[string]any) { m["expectedGeneration"] = nil }, InvalidRequest},
		"negative precondition":   {func(m map[string]any) { m["expectedGeneration"] = -1 }, InvalidRequest},
		"fractional precondition": {func(m map[string]any) { m["expectedGeneration"] = 0.5 }, InvalidRequest},
		"missing request id":      {func(m map[string]any) { delete(m, "requestID") }, InvalidRequest},
		"missing resource":        {func(m map[string]any) { delete(m, "resource") }, InvalidResource},
		"null resource":           {func(m map[string]any) { m["resource"] = nil }, InvalidResource},
		"wrong protocol":          {func(m map[string]any) { m["apiVersion"] = "union/v9" }, UnsupportedVersion},
		"foreign fields":          {func(m map[string]any) { m["operationID"] = "op-1" }, InvalidRequest},
	} {
		t.Run(name, func(t *testing.T) {
			m := applyRequest(t)
			tc.mutate(m)
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			r, err := DecodeRequest(bytes.NewReader(b))
			if tc.code == "" {
				if err != nil || r.ExpectedGeneration == nil || *r.ExpectedGeneration != 0 {
					t.Fatalf("creation rejected: %v", err)
				}
				return
			}
			var rpcError *Error
			if !errors.As(err, &rpcError) || rpcError.Code != tc.code {
				t.Fatalf("expected %s, got %v", tc.code, err)
			}
		})
	}
}

func TestReadRequests(t *testing.T) {
	for _, input := range []string{
		`{"apiVersion":"union/v1","method":"capabilities"}`,
		`{"apiVersion":"union/v1","method":"status"}`,
		`{"apiVersion":"union/v1","method":"status","target":{"kind":"Nepod","id":"vault"}}`,
		`{"apiVersion":"union/v1","method":"operation.get","operationID":"op-1"}`,
	} {
		if _, err := DecodeRequest(strings.NewReader(input)); err != nil {
			t.Fatal(err)
		}
	}
	for _, input := range []string{
		`{"apiVersion":"union/v1","method":"status","expectedGeneration":0}`,
		`{"apiVersion":"union/v1","method":"status","requestID":"req-1"}`,
		`{"apiVersion":"union/v1","method":"status","resource":null}`,
		`{"apiVersion":"union/v1","method":"capabilities","target":{"kind":"Nepod","id":"vault"}}`,
		`{"apiVersion":"union/v1","method":"status","target":{"kind":"Pod","id":"vault"}}`,
		`{"apiVersion":"union/v1","method":"operation.get"}`,
		`{"apiVersion":"union/v1","method":"shell"}`,
		`apiVersion: union/v1\nmethod: status`,
	} {
		if _, err := DecodeRequest(strings.NewReader(input)); err == nil {
			t.Fatal("invalid read request accepted")
		}
	}
	_, err := DecodeRequest(strings.NewReader(strings.Repeat("x", wire.MaxBytes+1)))
	var rpcError *Error
	if !errors.As(err, &rpcError) || rpcError.Code != RequestTooLarge {
		t.Fatalf("expected size error: %v", err)
	}
}

func TestBackupRunPreconditions(t *testing.T) {
	valid := `{"apiVersion":"union/v1","method":"backup.run","requestID":"backup-1","expectedGeneration":1,"target":{"kind":"Nepod","id":"vault"}}`
	if _, err := DecodeRequest(strings.NewReader(valid)); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		strings.Replace(valid, `"expectedGeneration":1,`, "", 1),
		strings.Replace(valid, `"expectedGeneration":1`, `"expectedGeneration":0`, 1),
		strings.Replace(valid, `"requestID":"backup-1",`, "", 1),
		strings.Replace(valid, `"Nepod"`, `"BackupRepository"`, 1),
		strings.Replace(valid, `"target":`, `"resource":null,"target":`, 1),
		strings.Replace(valid, `"target":`, `"limit":10,"target":`, 1),
	} {
		if _, err := DecodeRequest(strings.NewReader(input)); err == nil {
			t.Fatal("invalid backup accepted")
		}
	}
}

func TestRestoreVerifyPreconditions(t *testing.T) {
	valid := `{"apiVersion":"union/v1","method":"restore.verify","requestID":"restore-1","expectedGeneration":1,"backupOperationID":"op-backup","target":{"kind":"Nepod","id":"vault"}}`
	if _, err := DecodeRequest(strings.NewReader(valid)); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		strings.Replace(valid, `"backupOperationID":"op-backup",`, "", 1),
		strings.Replace(valid, `"op-backup"`, `"../escape"`, 1),
		strings.Replace(valid, `"expectedGeneration":1`, `"expectedGeneration":0`, 1),
		strings.Replace(valid, `"restore.verify"`, `"backup.run"`, 1),
		strings.Replace(valid, `"Nepod"`, `"BackupRepository"`, 1),
		strings.Replace(valid, `"target":`, `"operationID":"op-other","target":`, 1),
	} {
		if _, err := DecodeRequest(strings.NewReader(input)); err == nil {
			t.Fatal("invalid restore accepted")
		}
	}
}

func TestRemoteRestoreSourcePreconditions(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"missing destination": func(r map[string]any) { delete(r, "destinationID") },
		"missing generation":  func(r map[string]any) { delete(r, "destinationGeneration") },
		"zero generation":     func(r map[string]any) { r["destinationGeneration"] = 0 },
		"missing snapshot":    func(r map[string]any) { delete(r, "snapshotID") },
		"short snapshot":      func(r map[string]any) { r["snapshotID"] = "abc" },
		"uppercase snapshot":  func(r map[string]any) { r["snapshotID"] = strings.Repeat("A", 64) },
		"two sources":         func(r map[string]any) { r["backupOperationID"] = "op-backup" },
		"wrong method":        func(r map[string]any) { r["method"] = "backup.run" },
	} {
		t.Run(name, func(t *testing.T) {
			r := map[string]any{"apiVersion": Version, "method": "restore.verify", "requestID": "restore", "expectedGeneration": 1, "target": map[string]any{"kind": "Nepod", "id": "vault"}, "destinationID": "backup-b", "destinationGeneration": 1, "snapshotID": strings.Repeat("a", 64)}
			b, _ := json.Marshal(r)
			if _, err := DecodeRequest(bytes.NewReader(b)); err != nil {
				t.Fatal(err)
			}
			mutate(r)
			b, _ = json.Marshal(r)
			if _, err := DecodeRequest(bytes.NewReader(b)); err == nil {
				t.Fatal("invalid source accepted")
			}
		})
	}
}
func TestDeliveryTargetPreconditions(t *testing.T) {
	r := map[string]any{"apiVersion": Version, "method": "backup.deliver", "requestID": "deliver", "expectedGeneration": 1, "target": map[string]any{"kind": "BackupDestination", "id": "backup-b"}, "backupOperationID": "op-backup"}
	b, _ := json.Marshal(r)
	if _, err := DecodeRequest(bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	r["target"] = map[string]any{"kind": "Nepod", "id": "vault"}
	b, _ = json.Marshal(r)
	if _, err := DecodeRequest(bytes.NewReader(b)); err == nil {
		t.Fatal("wrong target accepted")
	}
}

func TestRecoveryExportRequestBoundary(t *testing.T) {
	request := Request{APIVersion: Version, Method: RecoveryExport, Target: &state.ResourceRef{Kind: spec.KindNepod, ID: "vault"}, RecipientKey: make([]byte, 32)}
	if _, err := EncodeRequest(request); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Request){
		func(r *Request) { r.Method = Status },
		func(r *Request) { r.RecipientKey = make([]byte, 31) },
		func(r *Request) { r.Target = nil },
		func(r *Request) { r.Target = &state.ResourceRef{Kind: spec.KindBackupDestination, ID: "vault"} },
		func(r *Request) { r.RequestID = "mutation" },
		func(r *Request) { r.OperationID = "other" },
	} {
		r := request
		mutate(&r)
		if _, err := EncodeRequest(r); err == nil {
			t.Fatal("invalid export accepted")
		}
	}
}
