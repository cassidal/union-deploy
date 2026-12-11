#!/bin/sh
# ONLY a fresh VM created for check-vms.py; no production host bootstrap.
set -eu
test "$(id -u)" = 0
test -f /etc/union-disposable-vm
. /etc/os-release
case "$ID:$VERSION_ID:$VERSION_CODENAME" in
  ubuntu:24.04:noble|ubuntu:26.04:resolute) ;;
  *) exit 1 ;;
esac
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq ca-certificates curl openssl python3 iptables
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
chmod 0644 /etc/apt/keyrings/docker.asc
printf '%s\n' "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $VERSION_CODENAME stable" > /etc/apt/sources.list.d/docker.list
apt-get update -qq
version=$(apt-cache madison docker-ce | awk '$3 ~ /^5:29.9.2-/ {print $3; exit}')
test -n "$version"
apt-get install -y -qq "docker-ce=$version" "docker-ce-cli=$version" containerd.io
systemctl enable --now docker
# Dedicated bounded staging configuration for outage tests.
install -d /etc/systemd/system/union-agent.service.d
cat > /etc/systemd/system/union-agent.service.d/staging.conf <<'UNIT'
[Service]
ExecStart=
ExecStart=/usr/local/bin/union-agent serve --state-dir /var/lib/union-agent --shutdown-timeout 20s --staging-max-bytes 1073741824 --staging-max-copies 2
UNIT
