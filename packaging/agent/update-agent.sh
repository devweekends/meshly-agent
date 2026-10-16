#!/bin/bash
# Point an installed agent at new coordinator / Piko addresses and restart it.
# The Meshly app runs this when you save new addresses in Settings.
# Usage: update-agent.sh COORDINATOR_URL PIKO_UPSTREAM_URL
set -euo pipefail
CP=$1
PIKO=$2
ENV=/opt/meshly/agent.env
[ -f "$ENV" ] || { echo "the agent is not installed"; exit 1; }
sed -i "s|^CP=.*|CP=$CP|; s|^PIKO=.*|PIKO=$PIKO|" "$ENV"
PIDFILE=/var/lib/meshly-agent/agent.pid
if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  kill -TERM -- "-$(cat "$PIDFILE")" 2>/dev/null || kill -TERM "$(cat "$PIDFILE")"
  sleep 3
fi
bash /opt/meshly/start-agent.sh
