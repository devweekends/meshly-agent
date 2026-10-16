#!/bin/bash
# Starts the Meshly agent in the background if it is not already running.
set -euo pipefail
. /opt/meshly/agent.env
PIDFILE=/var/lib/meshly-agent/agent.pid
if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  echo "The agent is already running."
  exit 0
fi
NAME=${NAME:-$(hostname)}
setsid /opt/meshly/agent -cp "$CP" -piko-url "$PIKO" -piko /opt/meshly/piko -key "$KEY" -name "$NAME" \
  -cpu "${CPU:-2000}" -mem "${MEM:-2048}" -state-dir /var/lib/meshly-agent -local 127.0.0.1:7070 \
  >> /var/log/meshly-agent.log 2>&1 < /dev/null &
echo $! > "$PIDFILE"
sleep 3
if kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  echo "The agent is running as $NAME (log: /var/log/meshly-agent.log)."
else
  echo "The agent stopped right away:"
  tail -5 /var/log/meshly-agent.log
  exit 1
fi
