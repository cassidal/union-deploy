package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"uniondeploy/internal/inventory"
	"uniondeploy/internal/maintenance"
	"uniondeploy/internal/process"
	"uniondeploy/internal/secrets"
	"uniondeploy/internal/transport"
	"uniondeploy/internal/wire"
)

func maintainCommand(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, stop := context.WithTimeout(ctx, 2*time.Hour)
	defer stop()
	var q maintenance.MaintenanceRequest
	var p maintenance.MaintenancePlan
	var err error
	if name == "union-agent" {
		if len(args) != 0 {
			return usage(stderr)
		}
		raw, e := wire.Read(stdin)
		if e != nil || wire.DecodeJSON(raw, &q) != nil {
			return usage(stderr)
		}
		p, err = maintenance.Maintain(ctx, q, "/usr/local/bin/restic", process.New(200*time.Millisecond))
	} else {
		f := flag.NewFlagSet("repository maintain", flag.ContinueOnError)
		f.SetOutput(io.Discard)
		host := f.String("host", "", "")
		inv := f.String("inventory", "", "")
		local := f.Bool("local", false, "")
		f.StringVar(&q.StateDir, "state-dir", "/var/lib/union-agent", "")
		f.StringVar(&q.ID, "id", "", "")
		f.StringVar(&q.RepositoryID, "repository-id", "", "")
		f.StringVar(&q.Owner, "owner", "", "")
		f.StringVar(&q.NepodID, "nepod", "", "")
		f.IntVar(&q.KeepLast, "keep-last", 0, "")
		keep := f.String("keep", "", "")
		password := f.String("password-file", "", "")
		f.StringVar(&q.ConfirmPlan, "confirm-plan", "", "")
		if f.Parse(args) != nil || f.NArg() != 0 || (*host == "") != *local || *password == "" {
			return usage(stderr)
		}
		if *keep != "" {
			q.Keep = strings.Split(*keep, ",")
		}
		q.Password, err = (secrets.Checker{Directory: filepath.Dir(*password)}).Environment(ctx, filepath.Base(*password))
		if err == nil {
			if *local {
				p, err = maintenance.Maintain(ctx, q, "/usr/local/bin/restic", process.New(200*time.Millisecond))
			} else {
				if *inv == "" {
					*inv, err = inventory.DefaultPath()
				}
				if err == nil {
					var h inventory.Host
					h, err = inventory.Lookup(*inv, *host)
					if err == nil {
						p, err = transport.Maintain(ctx, h, q)
					}
				}
			}
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "repository maintenance failed or locked; no automatic unlock; request a fresh plan after checking active uploads and repository health")
		return 1
	}
	return output(stdout, stderr, p)
}
