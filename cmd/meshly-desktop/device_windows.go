//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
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

// diskFreeMB is the free space on the drive that holds the agent's WSL distro:
// its disk is a file that grows there, and the agent inside it keeps lab
// templates within this (labHostReserveMB). Unlike a Mac's, that file does not
// get smaller when the agent removes something: the room is used again inside
// it, but does not go back to Windows. 0: not known.
func diskFreeMB() int {
	folder := agentDistroFolder()
	if folder == "" {
		return 0
	}
	p, err := windows.UTF16PtrFromString(folder)
	if err != nil {
		return 0
	}
	var free uint64 // what this user may still use, quotas included
	if windows.GetDiskFreeSpaceEx(p, &free, nil, nil) != nil {
		return 0
	}
	return int(free >> 20)
}

// agentDistroFolder is the folder that holds the disk of the distro the agent
// runs in, from the registry: it is read every few seconds, and asking wsl.exe
// would start a program each time. "" when there is none.
func agentDistroFolder() string {
	const lxss = `Software\Microsoft\Windows\CurrentVersion\Lxss`
	root, err := registry.OpenKey(registry.CURRENT_USER, lxss, registry.READ)
	if err != nil {
		return ""
	}
	defer root.Close()
	ids, err := root.ReadSubKeyNames(-1)
	if err != nil {
		return ""
	}
	if def, _, err := root.GetStringValue("DefaultDistribution"); err == nil {
		ids = append([]string{def}, ids...) // first, as wsl -l lists it
	}
	var names []string
	folders := map[string]string{}
	for _, id := range ids {
		k, err := registry.OpenKey(registry.CURRENT_USER, lxss+`\`+id, registry.READ)
		if err != nil {
			continue
		}
		name, _, nameErr := k.GetStringValue("DistributionName")
		base, _, baseErr := k.GetStringValue("BasePath")
		k.Close()
		if nameErr == nil && baseErr == nil {
			names, folders[name] = append(names, name), distroFolder(base)
		}
	}
	return folders[pickDistro(names)]
}
