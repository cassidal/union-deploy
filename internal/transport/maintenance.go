package transport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"uniondeploy/internal/inventory"
	"uniondeploy/internal/maintenance"
	"uniondeploy/internal/process"
	"uniondeploy/internal/wire"
)

func Maintain(ctx context.Context, host inventory.Host, q maintenance.MaintenanceRequest) (maintenance.MaintenancePlan, error) {
	var p maintenance.MaintenancePlan
	args, err := Arguments(host)
	if err != nil {
		return p, err
	}
	args[len(args)-1] = "/usr/local/bin/union-agent repository-maintain"
	input, err := json.Marshal(q)
	if err != nil || len(input) > 1<<20 {
		return p, maintenance.ErrMaintenance
	}
	var environment []string
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		environment = append(environment, "SSH_AUTH_SOCK="+socket)
	}
	result, err := process.New(200*time.Millisecond).RunCommand(ctx, process.Command{Executable: "/usr/bin/ssh", Args: args, Input: input, Environment: environment, OutputLimit: 1 << 20})
	if err != nil || result.Truncated {
		return p, errors.New("SSH maintenance failed; outcome may be unknown; request a new plan before retrying")
	}
	if wire.DecodeJSON(result.Stdout, &p) != nil {
		return p, maintenance.ErrMaintenance
	}
	return p, nil
}
