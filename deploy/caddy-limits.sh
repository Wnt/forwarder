#!/usr/bin/env bash
# How long Caddy keeps an idle visitor's connection, and how much memory it may
# take before it tidies up. Run by both kinds of deploy. Does nothing when they are
# in place already; when they were not, restarts Caddy and the daemon, and prints "set".
#
# HAProxy has 4096 connections for everybody, and Caddy's own five minutes let
# idle pages take them all: new visitors then get no answer. With 10 seconds more
# visitors come and go, which takes memory from Caddy, and the box has 1 GB for
# everything. Tried on a copy with 750 MB: 10000 open pages and 128 whole halls
# at once peaked at 628 MB; 15 seconds and no memory limit ran out and fell over.
set -euo pipefail
CONFIG="${CADDY_CONFIG:-/etc/caddy/Caddyfile}"
DROPIN="${CADDY_DROPIN:-/etc/systemd/system/caddy.service.d/limits.conf}"
ENV_FILE="${ENV_FILE:-/etc/forwarder/forwarder.env}"

new=$(mktemp); trap 'rm -f "$new" "$new".*' EXIT
python3 - "$CONFIG" > "$new" <<'PY'
import re, sys
text = open(sys.argv[1]).read()
limit = "\t\ttimeouts {\n\t\t\tidle 10s\n\t\t}\n"
if limit not in text:
    if re.search(r"^\tservers \{$", text, re.M):
        text = re.sub(r"^\tservers \{\n", "\tservers {\n" + limit, text, count=1, flags=re.M)
    else:  # no site tunnel: no servers block yet, so it goes first in the global options
        text = re.sub(r"^\{\n", "{\n\tservers {\n" + limit + "\t}\n", text, count=1, flags=re.M)
if limit not in text:
    sys.exit("no global options in " + sys.argv[1])
sys.stdout.write(text)
PY
printf '# Written by deploy/caddy-limits.sh.\n[Service]\nEnvironment=GOMEMLIMIT=350MiB\n' > "$new.unit"
if cmp -s "$new" "$CONFIG" && cmp -s "$new.unit" "$DROPIN"; then
  exit 0
fi

# A bad config must fail the deploy, not take the box's public listener down.
( set -a; source "$ENV_FILE"; set +a; caddy validate --adapter caddyfile --config "$new" ) >/dev/null 2>&1 \
  || { echo 'caddy validate failed; its limits are not changed' >&2; exit 1; }
cp "$CONFIG" "$new.before"
install -m 644 "$new" "$CONFIG"
mkdir -p "$(dirname "$DROPIN")"
install -m 644 "$new.unit" "$DROPIN"
systemctl daemon-reload
# Caddy waits for its open requests before it stops. Without the daemon there are none.
systemctl stop forwarder
failed=0
if ! systemctl restart caddy; then
  failed=1
  install -m 644 "$new.before" "$CONFIG"
  rm -f "$DROPIN"
  systemctl daemon-reload
  systemctl restart caddy || true
fi
systemctl start forwarder
[ "$failed" = 0 ] || { echo 'caddy did not start with its limits; they are taken back' >&2; exit 1; }
echo set
