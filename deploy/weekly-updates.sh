#!/usr/bin/env bash
# The box's one maintenance window: Debian's updates, kernel included, and a
# reboot when something still runs the old code. weekly-updates.timer starts it;
# install.sh turns Debian's own daily timers off, so nothing changes in between.
#
#   weekly-updates              what the timer runs
#   weekly-updates --dry-run    shows what it would install, changes nothing
#
# Only Debian's own packages of the installed release. Caddy and Go move with a
# deploy (install.sh).
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive

apt-get update -qq
if [ "${1:-}" = --dry-run ]; then
  exec unattended-upgrade --dry-run -v
fi
unattended-upgrade -v
apt-get clean

# A new kernel leaves reboot-required behind. An updated library does not, but a
# service that maps the deleted old one still runs it.
why=""
[ -e /run/reboot-required ] && why="a package asks for it"
if [ -z "$why" ] && grep -qsE '\.so[.0-9]* \(deleted\)$' /proc/[0-9]*/maps; then
  why="a running program uses a replaced library"
fi
if [ -z "$why" ]; then
  echo "no reboot needed"
  exit 0
fi

# Do not go down with a configuration that would not come back up.
nft -c -f /etc/nftables.conf
[ ! -f /etc/haproxy/haproxy.cfg ] || haproxy -c -q -f /etc/haproxy/haproxy.cfg
echo "rebooting: $why"
systemctl reboot
