package bootstrap

import (
	"context"

	"uniondeploy/internal/inventory"
)

// Uninstall removes the service and its executable. The agent's state directory
// contains the resources, schedules and backups needed after a reinstall.
func Uninstall(ctx context.Context, h inventory.Host) error {
	_, err := sshCommand(ctx, h, `set -eu
[ "$(id -u)" = 0 ] || { echo UNION_ERROR:root_required >&2; exit 1; }
`+locked(`
exec 8>/run/union-install.lock
flock -n 8
unit=/etc/systemd/system/union-agent.service
binary=/usr/local/bin/union-agent
conflict() { echo UNION_ERROR:agent_installation_conflict >&2; exit 1; }
for file in "$unit" "$binary"; do
  [ ! -L "$file" ] && { [ ! -e "$file" ] || [ -f "$file" ]; } || conflict
done
state=$(systemctl show -p LoadState --value union-agent.service) || [ "$state" = not-found ]
if [ "$state" != not-found ]; then
  [ "$(systemctl show -p FragmentPath --value union-agent.service)" = "$unit" ] || conflict
fi
if [ -f "$unit" ] || [ "$state" != not-found ]; then
  systemctl disable --now union-agent.service
fi
rm -f -- "$unit" "$binary"
systemctl daemon-reload
`), nil)
	return err
}
