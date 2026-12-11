// Package agent holds the scripts that install and run the Meshly agent on a
// laptop: in WSL on Windows, where they ship in Meshly.zip's agent folder
// (scripts/package-provider.sh), and in the Lima VM on a Mac, where the desktop
// app carries them (Scripts).
package agent

import "embed"

// Scripts are the agent's scripts, built into the Mac's desktop app.
//
//go:embed *.sh
var Scripts embed.FS
