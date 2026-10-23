//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// localAppData asks Windows for the user's Local AppData folder. %LOCALAPPDATA%
// is not set when the app is started by another service (for example through
// WMI), so the environment alone is not reliable.
func localAppData() string {
	if p, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0); err == nil && p != "" {
		return p
	}
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		return v
	}
	d, _ := os.UserConfigDir()
	return d
}
