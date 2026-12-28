#!/bin/bash
# Installs the lab tools (Firecracker and its jailer, the lab kernel, the guest
# agent) from this folder's labs-linux-ARCH.tar.gz, when it has one: with them
# the owner may share the laptop with Edorax's labs from the app. The agent
# finds them in its state folder. Only the bundle's six files are taken, and
# only if they match its SHA256SUMS. install-agent.sh and refresh-agent.sh run
# this (as root); nothing happens when the bundle is the one installed already.
# Usage: [STATE=/var/lib/meshly-agent] [ARCH=amd64|arm64] [HOST_OS=mac] install-labs.sh
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
STATE=${STATE:-/var/lib/meshly-agent}
case ${ARCH:-$(uname -m)} in x86_64 | amd64) ARCH=amd64 ;; aarch64 | arm64) ARCH=arm64 ;; *) ARCH=${ARCH:-$(uname -m)} ;; esac
LABS="$HERE/labs-linux-$ARCH.tar.gz"
[ -f "$LABS" ] || exit 0
SUM=$(sha256sum "$LABS" | cut -d' ' -f1)
[ "$(cat "$STATE/labs-tools.from" 2>/dev/null)" != "$SUM" ] || [ ! -d "$STATE/labs-tools" ] || exit 0
mkdir -p "$STATE"
T=$(mktemp -d "$STATE/labs-tools.new.XXXXXX")
if tar -xzmf "$LABS" -C "$T" --no-same-owner firecracker jailer vmlinux labguest SHA256SUMS VERSIONS 2>/dev/null &&
  [ "$(ls -A "$T" | wc -l)" = 6 ] && (cd "$T" && sha256sum --quiet -c SHA256SUMS); then
  chmod 0755 "$T" "$T/firecracker" "$T/jailer" "$T/labguest"
  chmod 0644 "$T/vmlinux" "$T/SHA256SUMS" "$T/VERSIONS"
  rm -rf "$STATE/labs-tools.old"
  [ ! -d "$STATE/labs-tools" ] || mv "$STATE/labs-tools" "$STATE/labs-tools.old"
  mv "$T" "$STATE/labs-tools"
  rm -rf "$STATE/labs-tools.old"
  echo "$SUM" > "$STATE/labs-tools.from"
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
