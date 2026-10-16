#!/bin/bash
# Build the folder you send a friend: Meshly.exe, the agent bundle, and a
# meshly.json with the public addresses, a member token and a fresh enrollment key.
# Usage: package-friend.sh COORDINATOR_URL PIKO_UPSTREAM_URL
set -euo pipefail
cd "$(dirname "$0")/.."
CP=${1%/}
PIKO=${2%/}
export CGO_ENABLED=0 GOFLAGS=-mod=mod GOCACHE=/root/.cache/go-build GOPATH=/root/go
OUT=dist/Meshly
rm -rf "$OUT" dist/Meshly.zip
mkdir -p "$OUT/agent"
KEY=$(fyp key create -uses 3 -ttl 168)
TOKEN=$(cat /var/lib/fyp/member-token)
# The same settings are built into the .exe, so it works even when started from inside the zip.
LD="-H windowsgui -s -w -X main.defaultCoordinator=$CP -X main.defaultPikoUpstream=$PIKO -X main.defaultToken=$TOKEN -X main.defaultEnrollKey=$KEY"
GOOS=windows GOARCH=amd64 go build -ldflags "$LD" -o "$OUT/Meshly.exe" ./cmd/meshly-desktop
GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o "$OUT/agent/meshly-agent" ./cmd/agent
cp /usr/local/bin/piko "$OUT/agent/piko"
for f in packaging/agent/*.sh; do sed 's/\r$//' "$f" > "$OUT/agent/$(basename "$f")"; done
sed 's/$/\r/' packaging/README-FRIEND.txt > "$OUT/README.txt"
cat > "$OUT/meshly.json" <<EOF
{
  "coordinator": "$CP",
  "piko_upstream": "$PIKO",
  "token": "$TOKEN",
  "enroll_key": "$KEY",
  "agent_api": "http://127.0.0.1:7070"
}
EOF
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
echo "enrollment key (3 uses, 7 days): $KEY"
