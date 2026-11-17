#!/bin/bash
# Installs the Meshly agent inside WSL Ubuntu (run as root). The Meshly app runs
# this for you from "This laptop" -> "Share this laptop", with a one-time key
# from Meshly's server. Running it again joins afresh (after the laptop was
# removed, or the server was reset).
# Usage: install-agent.sh COORDINATOR_URL PIKO_UPSTREAM_URL ENROLLMENT_KEY
set -euo pipefail
CP=$1
PIKO=$2
KEY=$3
HERE=$(cd "$(dirname "$0")" && pwd)

echo "[1/4] Installing Podman, the container runtime (first time only, takes a minute)..."
if ! command -v podman >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  apt-get install -y -qq podman crun >/dev/null
fi
podman --version
# VPS disks live in an XFS store that can clone them (decision 0021). Without
# xfsprogs the laptop still shares, only it hosts no VPSs.
if ! command -v mkfs.xfs >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive
  { apt-get install -y -qq xfsprogs >/dev/null 2>&1 || { apt-get update -qq && apt-get install -y -qq xfsprogs >/dev/null; }; } \
    || echo "warning: xfsprogs could not be installed: this laptop won't host VPSs"
fi

echo "[2/4] Configuring Podman..."
mkdir -p /etc/containers
if [ ! -f /etc/containers/containers.conf ]; then
  printf '[engine]\ncgroup_manager = "cgroupfs"\nevents_logger = "file"\n' > /etc/containers/containers.conf
fi

echo "[3/4] Installing the Meshly agent..."
STATE=/var/lib/meshly-agent
PIDFILE=$STATE/agent.pid
if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  kill -TERM -- "-$(cat "$PIDFILE")" 2>/dev/null || kill -TERM "$(cat "$PIDFILE")" || true
  sleep 3
fi
# Join afresh with the new key: forget the old identity and what it ran.
OLD=$(sed -n 's/.*"machine_id":"\([^"]*\)".*/\1/p' "$STATE/identity.json" 2>/dev/null || true)
[ -n "$OLD" ] && podman ps -aq --filter "label=fyp.machine=$OLD" | xargs -r podman rm -f >/dev/null || true
rm -f "$STATE/identity.json" "$STATE/state.json"
mkdir -p /opt/meshly "$STATE"
install -m 0755 "$HERE/meshly-agent" /opt/meshly/agent
rm -f /opt/meshly/piko # tunnels now open inside the agent (Piko's Go library)
install -m 0755 "$HERE/start-agent.sh" /opt/meshly/start-agent.sh
install -m 0755 "$HERE/update-agent.sh" /opt/meshly/update-agent.sh
umask 077
cat > /opt/meshly/agent.env <<EOF
CP=$CP
PIKO=$PIKO
KEY=$KEY
EOF

echo "[4/4] Starting the agent..."
bash /opt/meshly/start-agent.sh
