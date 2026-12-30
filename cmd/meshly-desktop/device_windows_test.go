package main

import "testing"

// Where WSL has a distro for the agent, the free space of the disk its files
// grow on is measured.
func TestDiskFreeOnWindows(t *testing.T) {
	folder := agentDistroFolder()
	if folder == "" {
		t.Skip("no WSL distro on this computer")
	}
	if free := diskFreeMB(); free <= 0 {
		t.Fatalf("the disk that holds %s: %d MB free", folder, free)
	}
}
