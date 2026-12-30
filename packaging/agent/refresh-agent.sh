#!/bin/bash
# Brings the installed agent up to the one that came with this Meshly, before
# the app starts it (decision 0059): opening a newer Meshly then updates the
# agent, where before only setting the laptop up again from nothing did. The
# laptop keeps its identity, what it runs, agent.env and the owner's choice
# (owner.json): only the program, its scripts and the lab tools change.
# On Windows the new agent is in this folder (Meshly.zip's agent folder). The
# Mac's app carries only the scripts: the agent comes from Meshly's server,
# downloaded only when the server's copy is newer than the one installed.
# Prints "::refresh updated" or "::refresh same" last. Run as root.
# Usage: refresh-agent.sh [COORDINATOR_URL]
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
CP=${1:-}
STATE=/var/lib/meshly-agent
[ -x /opt/meshly/agent ] || { echo "the agent is not installed"; exit 1; }
case $(uname -m) in x86_64) ARCH=amd64 ;; aarch64) ARCH=arm64 ;; *) ARCH=$(uname -m) ;; esac
HOST_OS=$(sed -n 's/^HOST_OS=//p' /opt/meshly/agent.env 2>/dev/null || true)

NEW="$HERE/meshly-agent"
if [ ! -f "$NEW" ] && [ -n "$CP" ]; then
  # -z: only when the server's is newer than the installed one.
  curl -fsSL --retry 2 -z /opt/meshly/agent -o "$NEW" "$CP/download/agent-linux-$ARCH" ||
    { rm -f "$NEW"; echo "Could not check Meshly's server for a newer agent: starting the one installed."; }
  L="$HERE/labs-linux-$ARCH.tar.gz"
  if [ -f "$STATE/labs-tools.from" ]; then
    curl -fsSL --retry 2 -z "$STATE/labs-tools.from" -o "$L" "$CP/download/labs-linux-$ARCH.tar.gz" 2>/dev/null || rm -f "$L"
  else
    curl -fsSL --retry 2 -o "$L" "$CP/download/labs-linux-$ARCH.tar.gz" 2>/dev/null || rm -f "$L"
  fi
  # Nothing newer on the server: curl wrote nothing, or an empty file.
  [ -s "$NEW" ] || rm -f "$NEW"
  [ -s "$L" ] || rm -f "$L"
fi

updated=no
if [ -f "$NEW" ] && ! cmp -s "$NEW" /opt/meshly/agent; then
  echo "Updating the agent to the one that came with this Meshly..."
  # The new stop script: an older one may trust a stale PID file.
  bash "$HERE/stop-agent.sh" 2>/dev/null || bash /opt/meshly/stop-agent.sh || true
  install -m 0755 "$NEW" /opt/meshly/agent
  updated=yes
fi
for f in start-agent.sh stop-agent.sh update-agent.sh install-labs.sh refresh-agent.sh; do
  if [ -f "$HERE/$f" ] && ! cmp -s "$HERE/$f" "/opt/meshly/$f"; then install -m 0755 "$HERE/$f" "/opt/meshly/$f"; fi
done
STATE=$STATE ARCH=$ARCH HOST_OS=$HOST_OS bash /opt/meshly/install-labs.sh
if [ $updated = yes ]; then echo "::refresh updated"; else echo "::refresh same"; fi
