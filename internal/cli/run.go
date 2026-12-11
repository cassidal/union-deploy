// Package cli contains the shared, testable entry points of both binaries.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"errors"
	"uniondeploy/internal/agent"
	"uniondeploy/internal/api"
	"uniondeploy/internal/backup"
	"uniondeploy/internal/doctor"
	"uniondeploy/internal/nepod"
	"uniondeploy/internal/repository"
	"uniondeploy/internal/spec"
)

const Version = "0.1.0-dev"

// Run returns a process exit code. Validation stays offline; serve owns local
// state, while doctor performs read-only environment checks.
func Run(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h")) {
		fmt.Fprintf(stdout, "%s — Union Deploy\n\nCommands:\n  version\n  validate <resource.yaml|resource.json|->\n  validate-request <request.json|->\n  doctor [--sqlite-only] [--state-dir PATH] [--docker-socket PATH]\n", name)
		if name == "union-agent" {
			fmt.Fprintln(stdout, "  serve [--state-dir PATH] [--socket PATH] [--shutdown-timeout 20s] [--runtime docker|disabled] [--docker-socket PATH] [--staging-max-bytes N] [--staging-max-copies N]\n  rpc [--socket PATH] < request.json\n  stage-vault ID < archive.tar.gz")
		} else {
			fmt.Fprintln(stdout, "  ui [--port 8787] [--inventory PATH] [--state-dir PATH] [--agent-bundle PATH]\n  hosts add --name NAME --address HOST --identity-file PATH --known-hosts-file PATH [--user root] [--port 22] [--inventory PATH]\n  hosts list [--inventory PATH] [--format json|text]\n  capabilities (--host NAME [--inventory PATH] | --socket PATH)\n  status (--all [--inventory PATH] | --host NAME [--inventory PATH] | --socket PATH) [--format json|text] [--kind KIND --id ID | --limit N --cursor CURSOR]\n  apply (--host NAME [--inventory PATH] | --socket PATH) --file PATH --request-id ID --expected-generation N\n  backup run (--host NAME | --socket PATH) --id ID --request-id ID --expected-generation N\n  backup deliver (--host NAME | --socket PATH) --id DESTINATION --backup-operation ID --request-id ID --expected-generation N\n  restore verify (--host NAME | --socket PATH) --id ID (--backup-operation ID | --destination ID --destination-generation N --snapshot SHA256) --request-id ID --expected-generation N\n  operation get (--host NAME [--inventory PATH] | --socket PATH) --id ID")
		}
		if name == "union" {
			fmt.Fprintln(stdout, "  recovery keygen --public-key PATH --private-key PATH\n  recovery export (--host NAME | --socket PATH) --id ID --public-key PATH --out PATH\n  recovery snapshots --kit PATH --private-key PATH --destination ID --work-dir NEW_PATH\n  recovery restore --kit PATH --private-key PATH --destination ID --snapshot SHA256 --work-dir NEW_PATH [--docker-socket PATH]\n  repository maintain (--host NAME | --local) --id ID --repository-id SHA256 --owner OWNER32 --nepod ID --password-file PATH --keep-last N [--keep SHA256,...] [--confirm-plan SHA256] [--state-dir PATH]")
		}
		fmt.Fprintln(stdout, "\nApply durably queues desired state. Linux Docker runtime executes Nepods and local stop-and-copy backups and isolated restore verification; encrypted restic delivery, autonomous schedules, bounded retries and staging limits are supported.")
		return 0
	}
	switch args[0] {
	case "ui":
		if name != "union" {
			return usage(stderr)
		}
		return uiCommand(args[1:], stdout, stderr)
	case "repository-maintain":
		if name != "union-agent" {
			return usage(stderr)
		}
		return maintainCommand(name, args[1:], stdin, stdout, stderr)
	case "repository":
		if name != "union" || len(args) < 2 || args[1] != "maintain" {
			return usage(stderr)
		}
		return maintainCommand(name, args[2:], stdin, stdout, stderr)
	case "recovery":
		if name != "union" {
			return usage(stderr)
		}
		return recoveryCommand(args[1:], stdout, stderr)
	case "repository-server":
		if name != "union-agent" {
			return usage(stderr)
		}
		flags := flag.NewFlagSet("repository-server", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		id := flags.String("id", "", "")
		quota := flags.Int64("quota", 0, "")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || spec.ValidateRepositoryID(*id) != nil || *quota <= 0 {
			return usage(stderr)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if repository.Serve(ctx, *id, *quota) != nil {
			fmt.Fprintln(stderr, "repository server failed")
			return 1
		}
		return 0

	case "stage-vault":
		if name != "union-agent" || len(args) != 2 || spec.ValidateID(args[1]) != nil {
			return usage(stderr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		digest, err := backup.StageVault(ctx, "/var/lib/union-agent", args[1], stdin)
		if err != nil {
			code := "vault_import_failed"
			switch {
			case errors.Is(err, backup.ErrImport):
				code = "vault_import_invalid"
			case errors.Is(err, backup.ErrDatabase):
				code = "vault_import_database"
			case errors.Is(err, backup.ErrSpace):
				code = "vault_import_space"
			}
			fmt.Fprintln(stderr, code)
			return 1
		}
		fmt.Fprintln(stdout, digest)
		return 0
	case "rpc":
		if name != "union-agent" {
			return usage(stderr)
		}
		return rpc(args[1:], stdin, stdout, stderr)
	case "hosts":
		if name != "union" {
			return usage(stderr)
		}
		return hosts(args[1:], stdout, stderr)
	case "status":
		if name != "union" {
			return usage(stderr)
		}
		return statusCommand(args[1:], stdout, stderr)
	case "capabilities", "apply", "operation", "backup", "restore":
		if name != "union" {
			return usage(stderr)
		}
		return control(args[0], args[1:], stdin, stdout, stderr)
	case "version":
		if len(args) != 1 {
			return usage(stderr)
		}
		return output(stdout, stderr, map[string]string{"program": name, "version": Version, "apiVersion": api.Version, "goVersion": runtime.Version()})
	case "validate", "validate-request":
		if len(args) != 2 {
			return usage(stderr)
		}
		var r io.Reader = stdin
		if args[1] != "-" {
			f, err := os.Open(args[1])
			if err != nil {
				fmt.Fprintln(stderr, "cannot open input file")
				return 1
			}
			defer f.Close()
			r = f
		}
		if args[0] == "validate-request" {
			req, err := api.DecodeRequest(r)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			return output(stdout, stderr, map[string]any{"valid": true, "apiVersion": req.APIVersion, "method": req.Method, "scope": "offline-schema-only"})
		}
		resource, err := spec.Decode(r)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return output(stdout, stderr, map[string]any{
			"valid": true, "apiVersion": spec.APIVersion, "kind": resource.ResourceKind(), "id": resource.ResourceID(),
			"scope": "offline-schema-only", "references": spec.CollectReferences(resource),
		})
	case "doctor":
		flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		dir := flags.String("state-dir", "/var/lib/union-agent", "")
		socket := flags.String("docker-socket", "/var/run/docker.sock", "")
		sqliteOnly := flags.Bool("sqlite-only", false, "")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
			return usage(stderr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		report := doctor.Run(ctx, doctor.Options{StateDir: *dir, DockerSocket: *socket, SQLiteOnly: *sqliteOnly})
		if code := output(stdout, stderr, report); code != 0 {
			return code
		}
		if *sqliteOnly {
			if report.Checks[0].Status == "ok" {
				return 0
			}
			return 1
		}
		if !report.EnvironmentReady {
			return 1
		}
		return 0
	case "serve":
		if name != "union-agent" {
			return usage(stderr)
		}
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		dir := flags.String("state-dir", "/var/lib/union-agent", "")
		shutdown := flags.Duration("shutdown-timeout", 20*time.Second, "")
		apiSocket := flags.String("socket", "", "")
		runtimeMode := flags.String("runtime", "", "")
		stagingBytes := flags.Int64("staging-max-bytes", 10<<30, "")
		stagingCopies := flags.Int("staging-max-copies", 16, "")
		dockerSocket := flags.String("docker-socket", "/var/run/docker.sock", "")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || (nepod.StagingLimits{MaxBytes: *stagingBytes, MaxCopies: *stagingCopies}).Validate() != nil || *shutdown < time.Second || *shutdown > time.Minute {
			return usage(stderr)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		logger := slog.New(slog.NewJSONHandler(stderr, nil))
		if err := agent.Run(ctx, agent.Config{StagingMaxBytes: *stagingBytes, StagingMaxCopies: *stagingCopies, StateDir: *dir, ShutdownTimeout: *shutdown, SocketPath: *apiSocket, Version: Version, Runtime: *runtimeMode, DockerSocket: *dockerSocket}, logger); err != nil {
			return 1
		}
		return 0
	default:
		fmt.Fprintln(stderr, "unknown or not yet implemented command; run help")
		return 2
	}
}

func usage(w io.Writer) int {
	fmt.Fprintln(w, "invalid arguments; run help")
	return 2
}

func output(stdout, stderr io.Writer, v any) int {
	e := json.NewEncoder(stdout)
	e.SetIndent("", "  ")
	if err := e.Encode(v); err != nil {
		fmt.Fprintln(stderr, "cannot write output")
		return 1
	}
	return 0
}
