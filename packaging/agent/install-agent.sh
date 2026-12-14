#!/bin/bash
# Installs the Meshly agent inside WSL Ubuntu on Windows, or in Meshly's Lima VM
# on a Mac (run as root). The Meshly app runs this for you from "This laptop" ->
# "Share this laptop", with a one-time key from Meshly's server. Running it
# again joins afresh (after the laptop was removed, or the server was reset).
# Usage: [NAME=...] [HOST_OS=mac] install-agent.sh COORDINATOR_URL PIKO_UPSTREAM_URL ENROLLMENT_KEY
#   NAME     the machine's name in the dashboard (default: this Linux's hostname)
#   HOST_OS  mac when this Linux is the Mac's VM: the dashboard shows it
set -euo pipefail
CP=$1
PIKO=$2
KEY=$3
HERE=$(cd "$(dirname "$0")" && pwd)
case $(uname -m) in x86_64) ARCH=amd64 ;; aarch64) ARCH=arm64 ;; *) ARCH=$(uname -m) ;; esac

# Meshly.zip brings the agent along. The Mac's app carries only these scripts:
# the agent, and the lab tools when the server has them for this CPU, come from
# Meshly's server.
if [ ! -f "$HERE/meshly-agent" ]; then
  echo "Downloading the agent ($ARCH) from $CP..."
  curl -fsSL --retry 3 -o "$HERE/meshly-agent" "$CP/download/agent-linux-$ARCH" ||
    { rm -f "$HERE/meshly-agent"; echo "Could not download the agent for $ARCH from $CP."; exit 1; }
  curl -fsSL --retry 3 -o "$HERE/labs-linux-$ARCH.tar.gz" "$CP/download/labs-linux-$ARCH.tar.gz" 2>/dev/null || {
    rm -f "$HERE/labs-linux-$ARCH.tar.gz"
    echo "    Note: Meshly's server has no lab tools for $ARCH yet: this machine can't run Edorax's labs (sharing apps is fine)."
  }
fi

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
# nftables keeps VPSs off the laptop's home network (the agent's guardrails),
# and a range of user ids gives each VPS a user namespace of its own, where
# root inside is nobody on the laptop (Podman takes it from "containers").
if ! command -v nft >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive
  { apt-get install -y -qq nftables >/dev/null 2>&1 || { apt-get update -qq && apt-get install -y -qq nftables >/dev/null; }; } \
    || echo "warning: nftables could not be installed: VPSs here aren't kept off the home network"
fi
# WireGuard's tools make VPSs' tunnels to Meshly's gateways: their private
# network, a fixed outgoing address, a public address of their own (decision
# 0044). Without them the laptop still hosts VPSs, only off that network.
if ! command -v wg >/dev/null; then
  export DEBIAN_FRONTEND=noninteractive
  { apt-get install -y -qq --no-install-recommends wireguard-tools >/dev/null 2>&1 \
      || { apt-get update -qq && apt-get install -y -qq --no-install-recommends wireguard-tools >/dev/null; }; } \
    || echo "warning: wireguard-tools could not be installed: VPSs here can't join Meshly's private network"
fi
for f in /etc/subuid /etc/subgid; do
  if ! grep -q '^containers:' "$f" 2>/dev/null; then
    [ -s "$f" ] && [ -n "$(tail -c1 "$f")" ] && echo >> "$f"
    echo "containers:2147483647:2147483648" >> "$f"
  fi
done

echo "[2/4] Configuring Podman..."
mkdir -p /etc/containers
if [ ! -f /etc/containers/containers.conf ]; then
  printf '[engine]\ncgroup_manager = "cgroupfs"\nevents_logger = "file"\n' > /etc/containers/containers.conf
fi

echo "[3/4] Installing the Meshly agent..."
STATE=/var/lib/meshly-agent
bash "$HERE/stop-agent.sh" # and wait until it has gone, or it would still look running below
# Join afresh with the new key: forget the old identity and what it ran.
OLD=$(sed -n 's/.*"machine_id":"\([^"]*\)".*/\1/p' "$STATE/identity.json" 2>/dev/null || true)
[ -n "$OLD" ] && podman ps -aq --filter "label=fyp.machine=$OLD" | xargs -r podman rm -f >/dev/null || true
rm -f "$STATE/identity.json" "$STATE/state.json"
mkdir -p /opt/meshly "$STATE"
install -m 0755 "$HERE/meshly-agent" /opt/meshly/agent
rm -f /opt/meshly/piko # tunnels now open inside the agent (Piko's Go library)
# The lab tools (Firecracker and its jailer, the lab kernel, the guest agent),
# when this package has them: with them the owner may share the laptop with
# Edorax's labs from the app. The agent finds them in its state folder. Only
# the bundle's six files are taken, and only if they match its SHA256SUMS.
LABS="$HERE/labs-linux-$ARCH.tar.gz"
if [ -f "$LABS" ]; then
  T=$(mktemp -d "$STATE/labs-tools.new.XXXXXX")
  if tar -xzmf "$LABS" -C "$T" --no-same-owner firecracker jailer vmlinux labguest SHA256SUMS VERSIONS 2>/dev/null &&
    [ "$(ls -A "$T" | wc -l)" = 6 ] && (cd "$T" && sha256sum --quiet -c SHA256SUMS); then
    chmod 0755 "$T" "$T/firecracker" "$T/jailer" "$T/labguest"
    chmod 0644 "$T/vmlinux" "$T/SHA256SUMS" "$T/VERSIONS"
    rm -rf "$STATE/labs-tools.old"
    [ ! -d "$STATE/labs-tools" ] || mv "$STATE/labs-tools" "$STATE/labs-tools.old"
    mv "$T" "$STATE/labs-tools"
    rm -rf "$STATE/labs-tools.old"
    if [ ! -e /dev/kvm ]; then
      if [ "${HOST_OS:-}" = mac ]; then
        echo "    Note: this Mac's VM has no /dev/kvm, so it can't run Edorax's labs (sharing apps is fine; labs need an Apple M3 chip or later, macOS 15 or later and Lima 1.0 or later)."
      else
        echo "    Note: this laptop's Linux has no /dev/kvm, so it can't run Edorax's labs (sharing apps is fine)."
      fi
    fi
  else
    rm -rf "$T"
    echo "warning: the lab tools in this package don't check out: this laptop can't run Edorax's labs"
  fi
fi
install -m 0755 "$HERE/start-agent.sh" /opt/meshly/start-agent.sh
install -m 0755 "$HERE/stop-agent.sh" /opt/meshly/stop-agent.sh
install -m 0755 "$HERE/update-agent.sh" /opt/meshly/update-agent.sh
umask 077
cat > /opt/meshly/agent.env <<EOF
CP=$CP
PIKO=$PIKO
KEY=$KEY
EOF
[ -z "${NAME:-}" ] || printf 'NAME=%q\n' "$NAME" >> /opt/meshly/agent.env
[ -z "${HOST_OS:-}" ] || printf 'HOST_OS=%q\n' "$HOST_OS" >> /opt/meshly/agent.env

echo "[4/4] Starting the agent..."
bash /opt/meshly/start-agent.sh
