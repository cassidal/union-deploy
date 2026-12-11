package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	"uniondeploy/internal/privatefs"

	"uniondeploy/internal/api"
	"uniondeploy/internal/docker"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/nepod"
	"uniondeploy/internal/recovery"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/transport"
)

func recoveryCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usage(stderr)
	}
	flags := flag.NewFlagSet("recovery", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	public := flags.String("public-key", "", "")
	private := flags.String("private-key", "", "")
	kitPath := flags.String("kit", "", "")
	out := flags.String("out", "", "")
	host := flags.String("host", "", "")
	socket := flags.String("socket", "", "")
	inv := flags.String("inventory", "", "")
	id := flags.String("id", "", "")
	destination := flags.String("destination", "", "")
	snapshot := flags.String("snapshot", "", "")
	work := flags.String("work-dir", "", "")
	restic := flags.String("restic", "/usr/local/bin/restic", "")
	dockerSocket := flags.String("docker-socket", "/var/run/docker.sock", "")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
		return usage(stderr)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, 30*time.Minute)
	defer stop()
	fail := func(code string) int {
		fmt.Fprintf(stderr, "recovery failed (%s); check private files, recipient key, repository identity and runtime\n", code)
		return 1
	}
	switch args[0] {
	case "keygen":
		if *public == "" || *private == "" || *public == *private {
			return usage(stderr)
		}
		p, s, err := recovery.Keygen()
		if err != nil {
			return fail("key_generation")
		}
		if recovery.WriteNew(*private, recovery.PrivateKey{Public: p, Private: s}) != nil {
			return fail("private_key_write")
		}
		if recovery.WriteNew(*public, recovery.PublicKey{Public: p}) != nil {
			return fail("public_key_write")
		}
		return output(stdout, stderr, map[string]string{"publicKey": *public, "privateKey": *private})
	case "export":
		if (*host == "") == (*socket == "") || *public == "" || *out == "" || spec.ValidateID(*id) != nil {
			return usage(stderr)
		}
		var key recovery.PublicKey
		if recovery.Read(*public, &key) != nil || len(key.Public) != 32 {
			return fail("recipient_key_read")
		}
		req := api.Request{APIVersion: api.Version, Method: api.RecoveryExport, Target: &state.ResourceRef{Kind: spec.KindNepod, ID: *id}, RecipientKey: key.Public}
		response, err := recoveryCall(ctx, *host, *socket, *inv, req)
		if err != nil || response.Error != nil {
			return fail("export_request")
		}
		var sealed recovery.Sealed
		if json.Unmarshal(response.Result, &sealed) != nil || recovery.WriteNew(*out, sealed) != nil {
			return fail("kit_write")
		}
		return output(stdout, stderr, map[string]string{"kit": *out, "recipient": sealed.Recipient})
	case "restore", "snapshots":
		if *kitPath == "" || *private == "" || !filepath.IsAbs(*work) || filepath.Clean(*work) != *work || privatefs.CheckPath(filepath.Dir(*work), true) != nil || spec.ValidateID(*destination) != nil {
			return usage(stderr)
		}
		var key recovery.PrivateKey
		var sealed recovery.Sealed
		if recovery.Read(*private, &key) != nil || recovery.Read(*kitPath, &sealed) != nil {
			return fail("private_files_read")
		}
		kit, err := recovery.Open(sealed, key.Public, key.Private)
		if err != nil {
			return fail("kit_decryption")
		}
		if args[0] == "snapshots" {
			if err = os.Mkdir(*work, 0700); err != nil {
				return fail("work_directory")
			}
			session, err := nepod.RecoverySession(ctx, kit, *destination, *work, *restic)
			if err != nil {
				return fail("repository_open")
			}
			defer session.Close()
			snapshots, err := session.Snapshots(ctx, "union-nepod:"+kit.NepodID+",union-owner:"+kit.Owner)
			if err != nil {
				return fail("snapshot_list")
			}
			return output(stdout, stderr, snapshots)
		}
		engine, err := docker.New(*dockerSocket)
		if err != nil {
			return fail("docker_open")
		}
		defer engine.Close()
		result, err := nepod.RecoverOffline(ctx, kit, *destination, *snapshot, *work, *restic, engine)
		if err != nil {
			return fail("restore_verification")
		}
		return output(stdout, stderr, result)
	default:
		return usage(stderr)
	}
}
func recoveryCall(ctx context.Context, host, socket, path string, request api.Request) (api.Response, error) {
	if socket != "" {
		return api.Call(ctx, socket, request)
	}
	if path == "" {
		var err error
		path, err = inventory.DefaultPath()
		if err != nil {
			return api.Response{}, err
		}
	}
	h, err := inventory.Lookup(path, host)
	if err != nil {
		return api.Response{}, err
	}
	return transport.Call(ctx, h, request)
}
