#!/bin/bash
# Starts the Meshly agent in the background if it is not already running.
set -euo pipefail
. /opt/meshly/agent.env
PIDFILE=/var/lib/meshly-agent/agent.pid
LOCAL=127.0.0.1:7070 # where Meshly's window reaches the agent
PID=$(cat "$PIDFILE" 2>/dev/null || true)
# The PID file outlives the agent when Ubuntu stops, and after a restart its
# number may belong to another program: only a process running the agent counts.
agent_alive() { [ -n "$PID" ] && tr '\0' ' ' 2>/dev/null < "/proc/$PID/cmdline" | grep -q '^/opt/meshly/agent '; }
if agent_alive; then
  echo "The agent is already running."
  exit 0
fi
# Another program on the window's address would answer in the agent's place, and
# the window would show that program's state instead (an old agent's "unknown
# machine token", so "Join again" forever).
HOLD=$(command -v ss >/dev/null && ss -Hltnp "sport = :${LOCAL##*:}" | grep -o 'users:(("[^"]*",pid=[0-9]*' | head -1 || true)
if [ -n "$HOLD" ]; then
  HOLDER=$(echo "$HOLD" | cut -d'"' -f2)
  PID=${HOLD##*pid=}
  if agent_alive; then # the agent itself, and only its PID file was lost
    echo "$PID" > "$PIDFILE"
    echo "The agent is already running."
    exit 0
  fi
  echo "Another program ($HOLDER) is using $LOCAL, the address Meshly's window uses to reach its agent, so the agent was not started."
  if [ "$HOLDER" = ccloud-agent ] || [ "$HOLDER" = meshly-agent ]; then
    echo "It is a server agent, installed with 'meshly join' (or 'ccloud join', its old name). Turn it off, then try again in Meshly:"
    if grep -qi microsoft /proc/version 2>/dev/null; then
      echo "  in PowerShell: wsl -d ${WSL_DISTRO_NAME:-Ubuntu} -u root -- systemctl disable --now $HOLDER"
    else
      echo "  in Terminal: limactl shell meshly sudo systemctl disable --now $HOLDER"
    fi
  fi
  exit 1
fi
NAME=${NAME:-$(hostname)}
# WireGuard's tools make VPSs' tunnels to Meshly's gateways (decision 0044). A
# laptop set up before them gets them here, in the background: the agent
# notices them within minutes, with no restart. Nothing of it reaches this
# script's output (the window waits for that to close).
if ! command -v wg >/dev/null && command -v apt-get >/dev/null; then
  setsid bash -c 'export DEBIAN_FRONTEND=noninteractive
    apt-get install -y -qq --no-install-recommends wireguard-tools \
      || { apt-get update -qq && apt-get install -y -qq --no-install-recommends wireguard-tools; }' \
    >/dev/null 2>&1 < /dev/null &
fi
# MESHLY_HOST_OS: in the Mac's VM the agent says it is a Mac (older agents ignore it).
MESHLY_HOST_OS=${HOST_OS:-} setsid /opt/meshly/agent -cp "$CP" -piko-url "$PIKO" -key "$KEY" -name "$NAME" \
  -cpu "${CPU:-2000}" -mem "${MEM:-2048}" -state-dir /var/lib/meshly-agent -local "$LOCAL" \
  >> /var/log/meshly-agent.log 2>&1 < /dev/null &
PID=$!
echo "$PID" > "$PIDFILE"
sleep 3
if agent_alive; then
  echo "The agent is running as $NAME (log: /var/log/meshly-agent.log)."
else
  echo "The agent stopped right away:"
  tail -5 /var/log/meshly-agent.log
  exit 1
fi
