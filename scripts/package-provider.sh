#!/bin/bash
# Build the provider app people download: Meshly.exe with Meshly's server
# addresses built in, the agent bundle, and a short readme, zipped as
# dist/Meshly.zip. No secret goes inside: providers log in, and the app gets a
# one-time key for their laptop when they share it.
# Usage: package-provider.sh SERVER_URL TUNNEL_URL
#   e.g. package-provider.sh https://meshly.vendorzone.tech https://tunnel.meshly.vendorzone.tech
set -euo pipefail
cd "$(dirname "$0")/.."
CP=${1%/}
PIKO=${2%/}
export CGO_ENABLED=0 GOFLAGS=-mod=mod
OUT=dist/Meshly
rm -rf "$OUT" dist/Meshly.zip
mkdir -p "$OUT/agent"
GOOS=windows GOARCH=amd64 go build -ldflags "-H windowsgui -s -w -X main.defaultCoordinator=$CP -X main.defaultPikoUpstream=$PIKO" \
  -o "$OUT/Meshly.exe" ./cmd/meshly-desktop
GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o "$OUT/agent/meshly-agent" ./cmd/agent
cp "$(command -v piko)" "$OUT/agent/piko"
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
ls -la dist/Meshly.zip
