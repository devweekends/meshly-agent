#!/bin/bash
# Build what providers download, with the platform's addresses built in and no
# secret inside (providers log in; a one-time key joins each machine):
#   dist/Meshly.zip                  Meshly.exe (Windows laptops) + the agent bundle for WSL
#   dist/download/ccloud-linux-amd64 the meshly CLI for Linux servers (and, as the other
#   dist/download/ccloud-*            ccloud-* files, for people's own Macs and Windows PCs: login, ssh)
# The CLI is meshly since 2026-11-23 (decision 0033), but its files keep their
# old ccloud-* names until the live server's meshly-deploy accepts meshly-*
# (operations.md, "Renaming the CLI's files"); the control plane hands each out
# under either name.
#   dist/download/agent-linux-amd64  the agent the CLI installs as a systemd service
# Copy dist/Meshly.zip and dist/download/* to the control plane's -download-dir.
# Usage: package-provider.sh SERVER_URL TUNNEL_URL
#   e.g. package-provider.sh https://meshly.vendorzone.tech https://tunnel.meshly.vendorzone.tech
set -euo pipefail
cd "$(dirname "$0")/.."
CP=${1%/}
PIKO=${2%/}
export CGO_ENABLED=0 GOFLAGS=-mod=mod
OUT=dist/Meshly
rm -rf "$OUT" dist/Meshly.zip dist/download
mkdir -p "$OUT/agent" dist/download
GOOS=windows GOARCH=amd64 go build -ldflags "-H windowsgui -s -w -X main.defaultCoordinator=$CP -X main.defaultPikoUpstream=$PIKO" \
  -o "$OUT/Meshly.exe" ./cmd/meshly-desktop
GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o "$OUT/agent/meshly-agent" ./cmd/agent
cp "$OUT/agent/meshly-agent" dist/download/agent-linux-amd64
GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o dist/download/ccloud-linux-amd64 ./cmd/meshly
GOOS=darwin GOARCH=arm64 go build -ldflags "-s -w" -o dist/download/ccloud-macos-arm64 ./cmd/meshly
GOOS=darwin GOARCH=amd64 go build -ldflags "-s -w" -o dist/download/ccloud-macos-amd64 ./cmd/meshly
GOOS=windows GOARCH=amd64 go build -ldflags "-s -w" -o dist/download/ccloud-windows-amd64.exe ./cmd/meshly
for f in packaging/agent/*.sh; do sed 's/\r$//' "$f" > "$OUT/agent/$(basename "$f")"; done
sed 's/$/\r/' packaging/README-PROVIDER.txt > "$OUT/README.txt"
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
