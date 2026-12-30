#!/bin/bash
# Build the Meshly desktop app as a Windows .exe (WebView2 window), from WSL.
set -euo pipefail
cd "$(dirname "$0")/.."
export CGO_ENABLED=0 GOFLAGS=-mod=mod GOCACHE=/root/.cache/go-build GOPATH=/root/go
mkdir -p dist
# The release these builds are (internal/version): VERSION, or the release tag
# this commit has (git describe: v0.1.0, or v0.1.0-3-g1a2b3c4 three commits
# after it), or none, and then they say dev and their commit.
VERSION=${VERSION:-$(git describe --tags --match 'v[0-9]*' --dirty 2>/dev/null || true)}
VER="-X github.com/devweekends/meshly-agent/internal/version.Version=$VERSION"
GOOS=windows GOARCH=amd64 go build -ldflags "-H windowsgui -s -w $VER" -o dist/Meshly.exe ./cmd/meshly-desktop
ls -la dist/Meshly.exe
