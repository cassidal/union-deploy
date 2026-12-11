#!/bin/sh
# Run from a verified release bundle on the Linux Docker host.
set -eu
if [ "$(id -u)" != 0 ] || [ "$#" -gt 1 ] || { [ "$#" = 1 ] && [ "$1" != --start ]; }; then
    echo 'usage: sudo ./install-agent.sh [--start]' >&2; exit 2
fi
exec 9>/run/union-install.lock
flock -n 9 || { echo 'another installation is running' >&2; exit 1; }
cd "$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
sha256sum --check --strict SHA256SUMS >/dev/null
python3 - <<'PY'
import json, platform
from pathlib import Path
m=json.loads(Path('release.json').read_text())
a={'x86_64':'amd64','aarch64':'arm64'}.get(platform.machine())
if platform.system()!='Linux' or a!=m['architecture']:
    raise SystemExit('release platform does not match host')
PY
# Never initialize or replace state as part of an upgrade.
was_active=false
if systemctl is-active --quiet union-agent.service; then was_active=true; fi
for dst in /usr/local/bin/union /usr/local/bin/union-agent /usr/local/bin/restic /etc/systemd/system/union-agent.service; do
    if [ -L "$dst" ]; then echo 'refusing a symlink at installation destination' >&2; exit 1; fi
done
# Stage every file before stopping admission. Rename on the same filesystem.
install -m 0755 bin/union /usr/local/bin/.union.new
install -m 0755 bin/union-agent /usr/local/bin/.union-agent.new
install -m 0755 bin/restic /usr/local/bin/.restic.new
install -m 0644 union-agent.service /etc/systemd/system/.union-agent.service.new
systemctl stop union-agent.service 2>/dev/null || { if [ "$was_active" = true ]; then exit 1; fi; }
mv -f /usr/local/bin/.union.new /usr/local/bin/union
mv -f /usr/local/bin/.union-agent.new /usr/local/bin/union-agent
mv -f /usr/local/bin/.restic.new /usr/local/bin/restic
mv -f /etc/systemd/system/.union-agent.service.new /etc/systemd/system/union-agent.service
systemctl daemon-reload
systemctl enable union-agent.service >/dev/null
if [ "$was_active" = true ] || [ "${1-}" = --start ]; then
    systemctl start union-agent.service
fi
echo 'Agent installed. Check capabilities, doctor, status and operation results before routing traffic.'
