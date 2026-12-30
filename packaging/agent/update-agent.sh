#!/bin/bash
# Point an installed agent at new coordinator / Piko addresses and restart it.
# The Meshly app runs this when Meshly's addresses change (a new Meshly that
# moved, or a copy started with other ones), and before starting a Mac's agent.
# Usage: update-agent.sh COORDINATOR_URL PIKO_UPSTREAM_URL
set -euo pipefail
CP=$1
PIKO=$2
ENV=/opt/meshly/agent.env
[ -f "$ENV" ] || { echo "the agent is not installed"; exit 1; }
sed -i "s|^CP=.*|CP=$CP|; s|^PIKO=.*|PIKO=$PIKO|" "$ENV"
bash /opt/meshly/stop-agent.sh # and wait until it has gone, or it would still look running
bash /opt/meshly/start-agent.sh
