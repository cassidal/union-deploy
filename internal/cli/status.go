package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"uniondeploy/internal/api"
	"uniondeploy/internal/fleet"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/transport"
)

type hostStatus = fleet.HostStatus
type fleetStatus = fleet.FleetStatus
type statusCaller = fleet.Caller

func collectFleet(ctx context.Context, inv inventory.Inventory, call statusCaller) fleetStatus {
	return fleet.Collect(ctx, inv, call)
}
func collectHost(ctx context.Context, host inventory.Host, call statusCaller) hostStatus {
	return fleet.CollectHost(ctx, host, call)
}

func statusCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	all := flags.Bool("all", false, "")
	host := flags.String("host", "", "")
	socket := flags.String("socket", "", "")
	path := flags.String("inventory", "", "")
	format := flags.String("format", "json", "")
	kind := flags.String("kind", "", "")
	id := flags.String("id", "", "")
	limit := flags.Uint("limit", 0, "")
	cursor := flags.String("cursor", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || (*format != "json" && *format != "text") || *limit > 200 || (*kind == "") != (*id == "") {
		return usage(stderr)
	}
	if *all {
		if *host != "" || *socket != "" || *kind != "" || *limit != 0 || *cursor != "" {
			return usage(stderr)
		}
	} else if (*host == "") == (*socket == "") || (*socket != "" && *path != "") {
		return usage(stderr)
	}
	req := api.Request{APIVersion: api.Version, Method: api.Status, Limit: uint16(*limit), Cursor: *cursor}
	if *kind != "" {
		req.Target = &state.ResourceRef{Kind: spec.Kind(*kind), ID: *id}
	}
	if _, err := api.EncodeRequest(req); err != nil {
		return usage(stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var inv inventory.Inventory
	if *socket == "" {
		var err error
		if *path == "" {
			*path, err = inventory.DefaultPath()
		}
		if err == nil {
			inv, err = inventory.Read(*path)
		}
		if err != nil {
			fmt.Fprintln(stderr, "cannot read private inventory")
			return 1
		}
	}
	if *all {
		result := collectFleet(ctx, inv, transport.Call)
		code := 0
		for _, h := range result.Hosts {
			if !h.Complete {
				code = 1
			}
		}
		if *format == "json" {
			if output(stdout, stderr, result) != 0 {
				return 1
			}
		} else if renderFleet(stdout, result) != nil {
			fmt.Fprintln(stderr, "cannot write output")
			return 1
		}
		return code
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var response api.Response
	var err error
	if *socket != "" {
		response, err = api.Call(ctx, *socket, req)
	} else {
		found := false
		for _, h := range inv.Hosts {
			if h.Name == *host {
				found = true
				response, err = transport.Call(ctx, h, req)
				break
			}
		}
		if !found {
			fmt.Fprintln(stderr, "host not found in inventory")
			return 1
		}
	}
	if err != nil {
		response = api.Failure("", api.Unavailable)
	}
	if *format == "json" {
		if output(stdout, stderr, response) != 0 {
			return 1
		}
	} else {
		if response.Error != nil {
			fmt.Fprintf(stderr, "status: %s. %s\n", safe(string(response.Error.Code)), state.NextAction(string(response.Error.Code)))
			return 1
		}
		var v api.StatusResult
		if json.Unmarshal(response.Result, &v) != nil || v.ObservedAt.IsZero() {
			fmt.Fprintln(stderr, "invalid status response")
			return 1
		}
		if renderStatus(stdout, v) != nil {
			fmt.Fprintln(stderr, "cannot write output")
			return 1
		}
	}
	if response.Error != nil {
		return 1
	}
	return 0
}
