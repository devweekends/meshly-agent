#!/bin/bash
# Stops the Meshly agent if it runs, and waits until it has gone, so that another
# can start: updates use it. Its apps run on, and the next agent takes them over
# (internal/agent/stopping.go); its lab machines stop, which can take a while.
# Starting the agent again before then found it "already running", and nothing
# started.
set -euo pipefail
PIDFILE=/var/lib/meshly-agent/agent.pid
PID=$(cat "$PIDFILE" 2>/dev/null || true)
# The PID file outlives the agent when Ubuntu stops, and after a restart its
# number may belong to another program: only a process running the agent counts.
agent_alive() { [ -n "$PID" ] && tr '\0' ' ' 2>/dev/null < "/proc/$PID/cmdline" | grep -q '^/opt/meshly/agent '; }
if agent_alive; then
  kill -TERM "$PID" 2>/dev/null || true
  for _ in $(seq 120); do
    agent_alive || break
    sleep 0.5
  done
  if agent_alive; then
    echo "The agent did not stop within a minute; stopping it now."
    kill -KILL -- "-$PID" 2>/dev/null || kill -KILL "$PID" 2>/dev/null || true
    sleep 1
  fi
fi
rm -f "$PIDFILE"
