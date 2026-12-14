//go:build !windows && !darwin

package main

// readDevice: on Linux the agent runs on the computer itself and measures it,
// so the app has nothing to add.
func readDevice() (cpuPct float64, totalMB, availMB int, ok bool) { return 0, 0, 0, false }

// diskFreeMB: the agent measures its own disk here.
func diskFreeMB() int { return 0 }
