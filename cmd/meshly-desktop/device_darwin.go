//go:build darwin

package main

import (
	"bufio"
	"log"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// readDevice on a Mac: the agent runs in a Linux VM and sees only the VM, so
// the app measures the whole Mac. Memory: its size, and the share the kernel
// counts as available (kern.memorystatus_level, the free share memory_pressure
// prints). CPU: how busy the Mac was over the last 2 s, from iostat, which
// keeps printing it while the app runs.
func readDevice() (cpuPct float64, totalMB, availMB int, ok bool) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil || total == 0 {
		return 0, 0, 0, false
	}
	level, err := unix.SysctlUint32("kern.memorystatus_level")
	if err != nil || level > 100 {
		return 0, 0, 0, false
	}
	cpu, ok := macCPU()
	if !ok {
		return 0, 0, 0, false
	}
	totalMB = int(total >> 20)
	return cpu, totalMB, totalMB * int(level) / 100, true
}

// diskFreeMB is the free space on the volume that holds the user's home,
// where Lima keeps Meshly's VM: its disk grows on the Mac's own disk, and the
// agent inside it keeps lab templates within this (labHostReserveMB). 0: not
// known.
func diskFreeMB() int {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0
	}
	var st unix.Statfs_t
	if unix.Statfs(home, &st) != nil {
		return 0
	}
	return int(st.Bavail * uint64(st.Bsize) >> 20)
}

var cpuSampler struct {
	once sync.Once
	mu   sync.Mutex
	busy float64
	ok   bool
}

func macCPU() (float64, bool) {
	cpuSampler.once.Do(func() { go sampleCPU() })
	cpuSampler.mu.Lock()
	defer cpuSampler.mu.Unlock()
	return cpuSampler.busy, cpuSampler.ok
}

func setCPU(busy float64, ok bool) {
	cpuSampler.mu.Lock()
	cpuSampler.busy, cpuSampler.ok = busy, ok
	cpuSampler.mu.Unlock()
}

// sampleCPU keeps iostat running: every 2 s it prints a line of CPU shares
// under a header (us sy id ...); busy is 100 - id. Its first line counts from
// when the Mac started, so it is skipped.
func sampleCPU() {
	for {
		cmd := exec.Command("/usr/sbin/iostat", "-n", "0", "-w", "2")
		out, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			log.Printf("iostat: %v", err)
			time.Sleep(time.Minute)
			continue
		}
		idle, first := -1, true
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			f := strings.Fields(sc.Text())
			if i := slices.Index(f, "id"); i >= 0 && slices.Contains(f, "us") {
				idle = i // the header (printed again now and then)
				continue
			}
			if idle < 0 || idle >= len(f) {
				continue
			}
			v, err := strconv.ParseFloat(f[idle], 64)
			if err != nil {
				continue
			}
			if first {
				first = false
				continue
			}
			setCPU(max(0, min(100, 100-v)), true)
		}
		cmd.Wait()
		setCPU(0, false)
		time.Sleep(5 * time.Second)
	}
}
