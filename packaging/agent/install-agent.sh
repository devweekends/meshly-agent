#!/bin/bash
# Installs the Meshly agent inside WSL Ubuntu (run as root). The Meshly app runs
# this for you from "This laptop" -> "Set up this laptop".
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

echo "[2/4] Configuring Podman..."
mkdir -p /etc/containers
if [ ! -f /etc/containers/containers.conf ]; then
  printf '[engine]\ncgroup_manager = "cgroupfs"\nevents_logger = "file"\n' > /etc/containers/containers.conf
fi

echo "[3/4] Installing the Meshly agent..."
mkdir -p /opt/meshly /var/lib/meshly-agent
install -m 0755 "$HERE/meshly-agent" /opt/meshly/agent
install -m 0755 "$HERE/piko" /opt/meshly/piko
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
