//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// readDevice measures the whole Windows computer: CPU busy since the previous
// call (GetSystemTimes) and physical memory (GlobalMemoryStatusEx).

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	lastIdle, lastTotal      uint64
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func readDevice() (cpuPct float64, totalMB, availMB int, ok bool) {
	var idle, kernel, user windows.Filetime
	if r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r == 0 {
		return 0, 0, 0, false
	}
	ft := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	i, total := ft(idle), ft(kernel)+ft(user) // kernel time includes idle time
	if lastTotal > 0 && total > lastTotal {
		cpuPct = 100 * (1 - float64(i-lastIdle)/float64(total-lastTotal))
	}
	lastIdle, lastTotal = i, total
	m := memoryStatusEx{}
	m.Length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, 0, 0, false
	}
	return max(0, min(100, cpuPct)), int(m.TotalPhys >> 20), int(m.AvailPhys >> 20), true
}

// diskFreeMB: not measured on Windows yet (WSL's disk grows on the
// computer's own disk too), so labs there keep only the agent's own reserve.
func diskFreeMB() int { return 0 }
