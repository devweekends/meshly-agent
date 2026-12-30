// Package version is which release of Meshly's agent, meshly CLI and desktop
// app a binary is. Before it, builds carried no version, so nobody could tell
// an old app from a new one except by when they downloaded it (2026-12-27).
//
// Versions are semantic (semver.org): vMAJOR.MINOR.PATCH. The middle number
// goes up for new features, the last for fixes only, the first for changes
// that break what people or older parts rely on. Under v1.0.0 the first stays 0.
// A release is a git tag on main (git tag -a v0.1.0), and its builds stamp it:
//
//	go build -ldflags "-X github.com/devweekends/meshly-agent/internal/version.Version=v0.1.0"
//
// scripts/package-provider.sh and scripts/build-desktop.sh do this from
// VERSION, or from git describe.
package version

import (
	"runtime/debug"
	"strings"
)

// Version is set at build time; empty in a plain go build.
var Version string

// String is the release, or "dev" for a build that wasn't stamped, with the
// commit it was built from when Go recorded one: "v0.1.0", "dev (1a2b3c4)",
// "dev (1a2b3c4, changed)".
func String() string {
	v := strings.TrimSpace(Version)
	if v != "" {
		return v
	}
	v = "dev"
	if c := commit(); c != "" {
		v += " (" + c + ")"
	}
	return v
}

// commit is the git commit Go stamped into the build (go build -buildvcs),
// short, with ", changed" when the checkout had changes; "" when none.
func commit() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev string
	var modified bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if rev != "" && modified {
		rev += ", changed"
	}
	return rev
}
