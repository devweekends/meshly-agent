#!/usr/bin/env bash
# labguest-code.sh ARCH: prints what the guest agent (cmd/labguest) is made of,
# as one SHA-256: the Go version, the build settings, and the name and bytes
# of every file of every package it builds from, the standard library aside
# (the Go version covers that). labs-tools.sh and labs-pvm-tools.sh write it
# into the bundle's VERSIONS as "labguest code ...", and the agent keys
# prepared labs on it (internal/agent/labs.go).
#
# Why not the binary's own SHA-256: Go writes the version of each module it
# builds from into the binary, in its file paths and build information, and
# no flag leaves them out. A go.mod bump of meshly-control-plane that changes
# nothing in pkg/labguest would still make every server prepare its labs
# again.
set -euo pipefail
arch=${1:?usage: labguest-code.sh ARCH (amd64 or arm64)}
cd "$(dirname "$0")/.."
{
	echo "labguest code v1"
	go env GOVERSION
	echo "linux/$arch CGO_ENABLED=0 -trimpath -buildvcs=false -ldflags=-s -w"
	# One line a file: package, folder, file (names as go list gives them,
	# sorted), then the file's name, size and bytes. Tabs, as folders can
	# hold spaces.
	CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go list -deps \
		-f '{{if not .Standard}}{{$p := .ImportPath}}{{$d := .Dir}}{{range .GoFiles}}{{$p}}{{"\t"}}{{$d}}{{"\t"}}{{.}}{{"\n"}}{{end}}{{range .SFiles}}{{$p}}{{"\t"}}{{$d}}{{"\t"}}{{.}}{{"\n"}}{{end}}{{range .EmbedFiles}}{{$p}}{{"\t"}}{{$d}}{{"\t"}}{{.}}{{"\n"}}{{end}}{{end}}' \
		./cmd/labguest |
		while IFS=$'\t' read -r pkg dir f; do
			echo "file $pkg/$f $(wc -c <"$dir/$f" | tr -d ' ')"
			cat "$dir/$f"
		done
} | if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi | cut -d' ' -f1
