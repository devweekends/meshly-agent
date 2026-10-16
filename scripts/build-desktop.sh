#!/bin/bash
# Build the Meshly desktop app as a Windows .exe (WebView2 window), from WSL.
set -euo pipefail
cd "$(dirname "$0")/.."
export CGO_ENABLED=0 GOFLAGS=-mod=mod GOCACHE=/root/.cache/go-build GOPATH=/root/go
mkdir -p dist
GOOS=windows GOARCH=amd64 go build -ldflags "-H windowsgui -s -w" -o dist/Meshly.exe ./cmd/meshly-desktop
ls -la dist/Meshly.exe
