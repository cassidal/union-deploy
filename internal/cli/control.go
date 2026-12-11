package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/transport"
)

func rpc(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rpc", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	socket := flags.String("socket", api.DefaultSocket, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return usage(stderr)
	}
	request, err := api.DecodeRequest(stdin)
	if err != nil {
		code := api.InvalidRequest
		var problem *api.Error
		if errors.As(err, &problem) {
			code = problem.Code
		}
		return output(stdout, stderr, api.Failure("", code))
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	response, err := api.Call(ctx, *socket, *request)
	if err != nil {
		response = api.Failure(request.RequestID, api.Unavailable)
	}
	// A complete protocol response, including a domain error, is transport success.
	return output(stdout, stderr, response)
}

func hosts(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "add" && args[0] != "list") {
		return usage(stderr)
	}
	flags := flag.NewFlagSet("hosts", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("inventory", "", "")
	format := "json"
	if args[0] == "list" {
		flags.StringVar(&format, "format", "json", "")
	}
	var host inventory.Host
	var port uint
	if args[0] == "add" {
		flags.StringVar(&host.Name, "name", "", "")
		flags.StringVar(&host.Address, "address", "", "")
		flags.StringVar(&host.User, "user", "root", "")
		flags.UintVar(&port, "port", 22, "")
		flags.StringVar(&host.IdentityFile, "identity-file", "", "")
		flags.StringVar(&host.KnownHostsFile, "known-hosts-file", "", "")
	}
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || (format != "json" && format != "text") {
		return usage(stderr)
	}
	if *path == "" {
		var err error
		*path, err = inventory.DefaultPath()
		if err != nil {
			fmt.Fprintln(stderr, "cannot locate inventory")
			return 1
		}
	}
	if args[0] == "add" {
		if port == 0 || port > 65535 {
			return usage(stderr)
		}
		host.Port = uint16(port)
		if err := host.Validate(); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		if err := inventory.Add(*path, host); err != nil {
			fmt.Fprintln(stderr, "cannot add host: inventory must be private and writable, with a unique host name")
			return 1
		}
		return output(stdout, stderr, host)
	}
	inv, err := inventory.Read(*path)
	if err != nil {
		fmt.Fprintln(stderr, "cannot read inventory: check format, version and private file permissions")
		return 1
	}
	if format == "text" {
		if renderInventory(stdout, inv) != nil {
			return 1
		}
		return 0
	}
	return output(stdout, stderr, inv)
}

func control(command string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	host := flags.String("host", "", "")
	socket := flags.String("socket", "", "")
	path := flags.String("inventory", "", "")
	request := api.Request{APIVersion: api.Version, Method: api.Method(command)}
	var filename, expected, id, destinationGeneration string
	switch command {
	case "restore":
		if len(args) == 0 || args[0] != "verify" {
			return usage(stderr)
		}
		args = args[1:]
		request.Method = api.RestoreVerify
		flags.StringVar(&id, "id", "", "")
		flags.StringVar(&request.RequestID, "request-id", "", "")
		flags.StringVar(&expected, "expected-generation", "", "")
		flags.StringVar(&request.BackupOperationID, "backup-operation", "", "")
		flags.StringVar(&request.DestinationID, "destination", "", "")
		flags.StringVar(&request.SnapshotID, "snapshot", "", "")
		flags.StringVar(&destinationGeneration, "destination-generation", "", "")
	case "backup":
		if len(args) == 0 || (args[0] != "run" && args[0] != "deliver") {
			return usage(stderr)
		}
		action := args[0]
		args = args[1:]
		request.Method = api.BackupRun
		if action == "deliver" {
			request.Method = api.BackupDeliver
			flags.StringVar(&request.BackupOperationID, "backup-operation", "", "")
		}
		flags.StringVar(&id, "id", "", "")
		flags.StringVar(&request.RequestID, "request-id", "", "")
		flags.StringVar(&expected, "expected-generation", "", "")
	case "apply":
		flags.StringVar(&filename, "file", "", "")
		flags.StringVar(&request.RequestID, "request-id", "", "")
		flags.StringVar(&expected, "expected-generation", "", "")
	case "operation":
		if len(args) == 0 || args[0] != "get" {
			return usage(stderr)
		}
		args = args[1:]
		request.Method = api.OperationGet
		flags.StringVar(&request.OperationID, "id", "", "")
	}
	if flags.Parse(args) != nil || flags.NArg() != 0 || (*host == "") == (*socket == "") || (*socket != "" && *path != "") {
		return usage(stderr)
	}
	if command == "backup" || command == "restore" {
		generation, err := strconv.ParseUint(expected, 10, 64)
		if err != nil {
			return usage(stderr)
		}
		request.ExpectedGeneration = &generation
		request.Target = &state.ResourceRef{Kind: spec.KindNepod, ID: id}
		if request.Method == api.BackupDeliver {
			request.Target.Kind = spec.KindBackupDestination
		}
		if destinationGeneration != "" {
			g, err := strconv.ParseUint(destinationGeneration, 10, 64)
			if err != nil {
				return usage(stderr)
			}
			request.DestinationGeneration = &g
		}
	}
	if command == "apply" {
		generation, err := strconv.ParseUint(expected, 10, 64)
		if err != nil || filename == "" || spec.ValidateID(request.RequestID) != nil {
			return usage(stderr)
		}
		request.ExpectedGeneration = &generation
		var reader io.Reader = stdin
		if filename != "-" {
			f, err := os.Open(filename)
			if err != nil {
				fmt.Fprintln(stderr, "cannot open resource file")
				return 1
			}
			defer f.Close()
			reader = f
		}
		resource, err := spec.Decode(reader)
		if err != nil {
			fmt.Fprintln(stderr, "invalid resource configuration")
			return 1
		}
		request.Resource, err = json.Marshal(resource)
		if err != nil {
			fmt.Fprintln(stderr, "cannot encode resource")
			return 1
		}
	}
	if _, err := api.EncodeRequest(request); err != nil {
		return usage(stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var response api.Response
	var err error
	if *socket != "" {
		response, err = api.Call(ctx, *socket, request)
	} else {
		if *path == "" {
			*path, err = inventory.DefaultPath()
		}
		if err != nil {
			fmt.Fprintln(stderr, "cannot locate inventory")
			return 1
		}
		target, lookupErr := inventory.Lookup(*path, *host)
		if lookupErr != nil {
			fmt.Fprintln(stderr, "cannot find host or read inventory")
			return 1
		}
		response, err = transport.Call(ctx, target, request)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	code := output(stdout, stderr, response)
	if code == 0 && response.Error != nil {
		return 1
	}
	return code
}
