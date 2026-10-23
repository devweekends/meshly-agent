//go:build !windows

package main

import "os"

func localAppData() string {
	if v := os.Getenv("LOCALAPPDATA"); v != "" {
		return v
	}
	d, _ := os.UserConfigDir()
	return d
}
