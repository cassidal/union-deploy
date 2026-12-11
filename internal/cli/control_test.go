package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/store"
)

func TestCLIAndRPCThroughUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "union-cli-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	s, err := store.Open(context.Background(), filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	socket := filepath.Join(dir, "agent.sock")
	checker := secrets.Checker{Directory: filepath.Join(dir, "state", "secrets")}
	server, err := api.Start(socket, api.NewHandler(s, checker.Check, "test"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		server.Shutdown(ctx)
	}()
	invoke := func(name string, args []string, input string, want int) api.Response {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := Run(name, args, strings.NewReader(input), &out, &stderr); code != want {
			t.Fatalf("%v returned %d: %s %s", args, code, out.String(), stderr.String())
		}
		var r api.Response
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			t.Fatalf("non-JSON stdout: %s", out.String())
		}
		return r
	}
	invoke("union", []string{"capabilities", "--socket", socket}, "", 0)
	invoke("union-agent", []string{"rpc", "--socket", socket}, `{"apiVersion":"union/v1","method":"status"}`, 0)
	b, _ := os.ReadFile("../../examples/vaultwarden.yaml")
	resource, err := spec.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	n := resource.(*spec.Nepod)
	n.Spec.Backup = nil
	n.Spec.Container.Secrets = nil
	document, _ := json.Marshal(n)
	args := []string{"apply", "--socket", socket, "--file", "-", "--request-id", "test-create", "--expected-generation", "0"}
	a := invoke("union", args, string(document), 0)
	bresp := invoke("union", args, string(document), 0)
	if !bytes.Equal(a.Result, bresp.Result) {
		t.Fatal("CLI retry changed operation")
	}
	var accepted api.Accepted
	json.Unmarshal(a.Result, &accepted)
	invoke("union", []string{"operation", "get", "--socket", socket, "--id", accepted.OperationID}, "", 0)
	backupArgs := []string{"backup", "run", "--socket", socket, "--id", "vault", "--request-id", "backup-1", "--expected-generation", "1"}
	busy := invoke("union", backupArgs, "", 1)
	if busy.Error == nil || busy.Error.Code != api.Conflict {
		t.Fatal("unapplied backup accepted")
	}
	op, err := s.Operation(context.Background(), accepted.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []store.ExecutionAction{store.Claim, store.Intent, store.StepDone, store.Finish} {
		op, err = s.Move(context.Background(), op.ID, op.Revision, action, strings.Repeat("a", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
	first := invoke("union", backupArgs, "", 0)
	again := invoke("union", backupArgs, "", 0)
	if !bytes.Equal(first.Result, again.Result) {
		t.Fatal("backup retry changed identity")
	}

	json.Unmarshal(first.Result, &accepted)
	backupOp, err := s.Operation(context.Background(), accepted.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	backupOp, err = s.Move(context.Background(), backupOp.ID, backupOp.Revision, store.Claim, strings.Repeat("b", 64), "fixture", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetBackup(context.Background(), backupOp.ID, "copying", "container", "", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err = s.SetBackup(context.Background(), backupOp.ID, "ready", "container", "", &now); err != nil {
		t.Fatal(err)
	}
	for _, action := range []store.ExecutionAction{store.Intent, store.StepDone, store.Finish} {
		backupOp, err = s.Move(context.Background(), backupOp.ID, backupOp.Revision, action, strings.Repeat("b", 64), "fixture", "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
	}
	restoreArgs := []string{"restore", "verify", "--socket", socket, "--id", "vault", "--request-id", "restore-1", "--expected-generation", "1", "--backup-operation", backupOp.ID}
	restored := invoke("union", restoreArgs, "", 0)
	restoredAgain := invoke("union", restoreArgs, "", 0)
	if !bytes.Equal(restored.Result, restoredAgain.Result) {
		t.Fatal("restore retry changed identity")
	}
	restoreRPC := `{"apiVersion":"union/v1","method":"restore.verify","requestID":"restore-1","expectedGeneration":1,"target":{"kind":"Nepod","id":"vault"},"backupOperationID":"` + backupOp.ID + `"}`
	rpcReply := invoke("union-agent", []string{"rpc", "--socket", socket}, restoreRPC, 0)
	if !bytes.Equal(restored.Result, rpcReply.Result) {
		t.Fatal("RPC restore changed identity")
	}
	args[len(args)-3] = "other-request"
	r := invoke("union", args, string(document), 1)
	if r.Error == nil || r.Error.Code != api.GenerationConflict {
		t.Fatal("CLI conflict missing")
	}
	r = invoke("union-agent", []string{"rpc", "--socket", socket}, `{"apiVersion":"union/v1","method":"operation.get","operationID":"missing"}`, 0)
	if r.Error == nil || r.Error.Code != api.NotFound {
		t.Fatal("RPC domain error is not a complete response")
	}
	r = invoke("union-agent", []string{"rpc", "--socket", socket + "-missing"}, `{"apiVersion":"union/v1","method":"status"}`, 0)
	if r.Error == nil || r.Error.Code != api.Unavailable {
		t.Fatal("missing service not reported")
	}
}

func TestCLIRequiresExplicitSafeApplyArguments(t *testing.T) {
	for _, args := range [][]string{{"apply", "--socket", "/tmp/a", "--file", "-"}, {"status", "--host", "a", "--socket", "/tmp/b"}, {"status", "--socket", "/tmp/a", "--kind", "Nepod"}, {"operation", "delete"}} {
		var out, stderr bytes.Buffer
		if code := Run("union", args, strings.NewReader(""), &out, &stderr); code != 2 || out.Len() != 0 {
			t.Fatalf("invalid CLI args accepted: %v", args)
		}
	}
}
