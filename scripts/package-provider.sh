#!/bin/bash
# Build what providers download, with the platform's addresses built in and no
# secret inside (providers log in; a one-time key joins each machine):
#   dist/Meshly.zip                  Meshly.exe (Windows laptops) + the agent bundle for WSL
#   dist/download/ccloud-linux-*     the meshly CLI for Linux servers, x86-64 (amd64) and ARM (arm64)
#   dist/download/ccloud-*           the same CLI for people's own Macs and Windows PCs: login, ssh
# The CLI is meshly since 2026-11-23 (decision 0033), but its files keep their
# old ccloud-* names until the live server's meshly-deploy accepts meshly-*
# (operations.md, "Renaming the CLI's files"); the control plane hands each out
# under either name.
#   dist/download/agent-linux-amd64  the agent the CLI installs as a systemd service
#   dist/download/meshly-desktop-macos  the desktop app for Macs with Apple chips:
#                                    install.sh makes it Meshly.app; it runs the agent in a
#                                    Lima VM, which downloads agent-linux-arm64 at setup
#   dist/download/agent-linux-arm64  the agent for ARM Linux: ARM servers and the Mac's VM
#   dist/download/meshly-gateway-*   Meshly's gateway, for Meshly's own servers (decision 0044)
#   dist/download/labs-linux-amd64.tar.gz  the x86-64 lab tools (Firecracker, the
#                                    lab kernel, the guest agent), also in Meshly.zip's
#                                    agent folder, for Linux servers with KVM and
#                                    Windows laptops whose WSL has it: they can then
#                                    share with Edorax's labs (scripts/labs-tools.sh)
#   dist/download/VERSION            the release these are, such as v0.1.1: the
#                                    control plane tells machines on an older one
#                                    to update (meshly-control-plane decision 0057).
#                                    Meshly.zip carries it too (Meshly/VERSION): the
#                                    control plane offers desktop apps the release the
#                                    zip says it is, so a half-replaced downloads folder
#                                    never offers an old zip as a new one (decision 0060)
#   dist/download/labs-linux-arm64.tar.gz  the ARM ones, for Macs (M3 or later and
#                                    macOS 15 or later): their VM downloads them at setup
# Copy dist/Meshly.zip and dist/download/* to the control plane's -download-dir.
# Usage: [LABS_KERNEL=vmlinux] [LABS_KERNEL_PVM=vmlinux-pvm] [LABS_KERNEL_ARM64=Image] package-provider.sh SERVER_URL TUNNEL_URL
#   e.g. package-provider.sh https://meshly.vendorzone.tech https://tunnel.meshly.vendorzone.tech
#   LABS_KERNEL is the x86-64 lab kernel, LABS_KERNEL_ARM64 the ARM one
#   (scripts/labs-kernel/build.sh; CI builds both): without one, the package
#   has no lab tools for that CPU, and says so.
#   LABS_FIRECRACKER may name Firecracker's x86-64 release tarball, already
#   downloaded (checked all the same); LABS_FIRECRACKER_ARM64 the ARM one.
set -euo pipefail
cd "$(dirname "$0")/.."
CP=${1%/}
PIKO=${2%/}
# The release these builds are (internal/version): VERSION, or the release tag
# this commit has (git describe: v0.1.0, or v0.1.0-3-g1a2b3c4 three commits
# after it), or none, and then they say dev and their commit.
VERSION=${VERSION:-$(git describe --tags --match 'v[0-9]*' --dirty 2>/dev/null || true)}
VER="-X github.com/devweekends/meshly-agent/internal/version.Version=$VERSION"
CLI_LDFLAGS="-s -w $VER -X main.defaultServer=$CP"
export CGO_ENABLED=0 GOFLAGS=-mod=mod
OUT=dist/Meshly
rm -rf "$OUT" dist/Meshly.zip dist/download
mkdir -p "$OUT/agent" dist/download
GOOS=windows GOARCH=amd64 go build -ldflags "-H windowsgui -s -w $VER -X main.defaultCoordinator=$CP -X main.defaultPikoUpstream=$PIKO" \
  -o "$OUT/Meshly.exe" ./cmd/meshly-desktop
GOOS=linux GOARCH=amd64 go build -ldflags "-s -w $VER" -o "$OUT/agent/meshly-agent" ./cmd/agent
cp "$OUT/agent/meshly-agent" dist/download/agent-linux-amd64
GOOS=darwin GOARCH=arm64 go build -ldflags "-s -w $VER -X main.defaultCoordinator=$CP -X main.defaultPikoUpstream=$PIKO" \
  -o dist/download/meshly-desktop-macos ./cmd/meshly-desktop
GOOS=linux GOARCH=arm64 go build -ldflags "-s -w $VER" -o dist/download/agent-linux-arm64 ./cmd/agent
GOOS=linux GOARCH=amd64 go build -ldflags "$CLI_LDFLAGS" -o dist/download/ccloud-linux-amd64 ./cmd/meshly
GOOS=linux GOARCH=arm64 go build -ldflags "$CLI_LDFLAGS" -o dist/download/ccloud-linux-arm64 ./cmd/meshly
GOOS=darwin GOARCH=arm64 go build -ldflags "$CLI_LDFLAGS" -o dist/download/ccloud-macos-arm64 ./cmd/meshly
GOOS=darwin GOARCH=amd64 go build -ldflags "$CLI_LDFLAGS" -o dist/download/ccloud-macos-amd64 ./cmd/meshly
GOOS=windows GOARCH=amd64 go build -ldflags "$CLI_LDFLAGS" -o dist/download/ccloud-windows-amd64.exe ./cmd/meshly
# Meshly's gateway (decision 0044), for the servers Meshly rents near its
# providers: install-gateway.sh fetches it. Named meshly-gateway-ARCH, a name
# the live server's meshly-deploy already accepts. Its code is in
# meshly-control-plane: this builds the version go.mod names.
GATEWAY=github.com/devweekends/meshly-control-plane/cmd/gateway
GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o dist/download/meshly-gateway-amd64 "$GATEWAY"
GOOS=linux GOARCH=arm64 go build -ldflags "-s -w" -o dist/download/meshly-gateway-arm64 "$GATEWAY"
for f in packaging/agent/*.sh; do sed 's/\r$//' "$f" > "$OUT/agent/$(basename "$f")"; done
if [ -n "${LABS_KERNEL:-}" ]; then
  bash scripts/labs-tools.sh amd64 "$LABS_KERNEL" dist/download/labs-linux-amd64.tar.gz ${LABS_FIRECRACKER:+"$LABS_FIRECRACKER"}
  cp dist/download/labs-linux-amd64.tar.gz "$OUT/agent/"
else
  echo "package-provider.sh: no LABS_KERNEL, so no x86-64 lab tools: Linux servers and Windows laptops can't share with Edorax's labs" >&2
fi
# PVM: x86-64 servers without hardware KVM (meshly-control-plane docs/labs-pvm.md) download this
# one with sudo meshly labs pvm. LABS_CLOUD_HYPERVISOR may name its binary,
# already downloaded (checked all the same).
if [ -n "${LABS_KERNEL_PVM:-}" ]; then
  bash scripts/labs-pvm-tools.sh "$LABS_KERNEL_PVM" dist/download/labs-pvm-linux-amd64.tar.gz ${LABS_CLOUD_HYPERVISOR:+"$LABS_CLOUD_HYPERVISOR"}
else
  echo "package-provider.sh: no LABS_KERNEL_PVM, so no PVM lab tools: servers without hardware KVM can't share with Edorax's labs" >&2
fi
if [ -n "${LABS_KERNEL_ARM64:-}" ]; then
  bash scripts/labs-tools.sh arm64 "$LABS_KERNEL_ARM64" dist/download/labs-linux-arm64.tar.gz ${LABS_FIRECRACKER_ARM64:+"$LABS_FIRECRACKER_ARM64"}
else
  echo "package-provider.sh: no LABS_KERNEL_ARM64, so no ARM lab tools: Macs can't share with Edorax's labs" >&2
fi
sed 's/$/\r/' packaging/README-PROVIDER.txt > "$OUT/README.txt"
# Only a release (vX.Y.Z, from the tag or VERSION) goes in VERSION: a build
# from no release, or one with changes, must not tell machines to update to it.
case "$VERSION" in
  v[0-9]*.[0-9]*.[0-9]*) case "$VERSION" in *-dirty|*-g[0-9a-f]*) ;; *) echo "$VERSION" > dist/download/VERSION; cp dist/download/VERSION "$OUT/VERSION" ;; esac ;;
esac
python3 - <<'PY'
import os, zipfile
root = "dist/Meshly"
with zipfile.ZipFile("dist/Meshly.zip", "w", zipfile.ZIP_DEFLATED) as z:
    for d, _, files in os.walk(root):
        for f in files:
            p = os.path.join(d, f)
            z.write(p, os.path.relpath(p, "dist"))
PY
ls -la dist/Meshly.zip dist/download
