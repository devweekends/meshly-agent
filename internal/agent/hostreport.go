package agent

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devweekends/meshly-agent/internal/labsvm"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Host reporter: measures the machine the agent runs on (the owner's programs
// included) from /proc, and works out how much is free for new work after
// keeping a reserve for the owner. Linux only: on Windows that is the WSL2
// virtual machine, so the desktop app also hands in the whole computer's
// numbers (the device), and free capacity respects both.
type HostReporter struct {
	ReserveMemMB int // 0 = automatic: the larger of 512 MB and 10% of RAM

	mu        sync.Mutex
	lastBusy  uint64
	lastTotal uint64
	last      proto.HostReport
	device    proto.DeviceReport
}

// kvmWorks says whether /dev/kvm opens here and is the CPU's own
// virtualization (internal/labsvm), read once per agent start: a microVM tier
// of VPS needs it, and some Windows builds have stopped offering nested
// virtualization to WSL, so it is asked again each time the agent starts.
// PVM's /dev/kvm runs lab machines only, with a kernel of their own.
func kvmWorks() bool { return labsVM().Kind == labsvm.KVM }

// deviceFresh is how long the desktop app's last device report counts.
const deviceFresh = 15 * time.Second

func (h *HostReporter) SetDevice(d proto.DeviceReport) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d.At = time.Now().UnixMilli()
	h.device = d
}

// Device returns the desktop app's last report if it is recent.
func (h *HostReporter) Device() (proto.DeviceReport, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.device, h.device.MemTotalMB > 0 && time.Since(time.UnixMilli(h.device.At)) < deviceFresh
}

func (h *HostReporter) Reserve(totalMB int) int {
	if h.ReserveMemMB > 0 {
		return h.ReserveMemMB
	}
	return max(512, totalMB/10)
}

// Read measures now. CPU busy is the share of time since the previous call.
func (h *HostReporter) Read() proto.HostReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	var r proto.HostReport
	total, avail := meminfo()
	r.MemTotalMB, r.MemAvailMB = total, avail
	busy, all := cpuTimes()
	if h.lastTotal > 0 && all > h.lastTotal {
		r.CPUBusyPct = 100 * float64(busy-h.lastBusy) / float64(all-h.lastTotal)
	} else {
		r.CPUBusyPct = h.last.CPUBusyPct
	}
	h.lastBusy, h.lastTotal = busy, all
	cores := runtime.NumCPU()
	r.HWCPUMilli, r.HWMemMB = cores*1000, total
	r.KVM = kvmWorks()
	reserveCPU := cores * 100 // keep 10% of the CPU for the owner
	r.FreeCPUMilli = max(0, int((100-r.CPUBusyPct)/100*float64(cores*1000))-reserveCPU)
	r.FreeMemMB = max(0, avail-h.Reserve(total))
	// The whole computer may be busier than the WSL machine shows (the owner's
	// Windows programs): free CPU is what both have left. Windows' free memory
	// is reported but not yet used for placement: on a busy 8 GB laptop it sits
	// below any useful reserve while WSL still has room; the eviction guard
	// watches WSL's memory.
	if d := h.device; d.MemTotalMB > 0 && time.Since(time.UnixMilli(d.At)) < deviceFresh {
		dev := d
		r.Device = &dev
		r.FreeCPUMilli = min(r.FreeCPUMilli, max(0, int((100-d.CPUBusyPct)/100*float64(cores*1000))-reserveCPU))
	}
	h.last = r
	return r
}

func (h *HostReporter) Last() proto.HostReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

// MaxOffer is the most this machine may offer: its cores less a tenth, and its
// memory less the owner's reserve. The control plane applies the same cap.
func (h *HostReporter) MaxOffer() (cpuMilli, memMB int) {
	total, _ := meminfo()
	cores := runtime.NumCPU() * 1000
	return cores - cores/10, max(0, total-h.Reserve(total))
}

// osName is what the control plane shows for this machine: windows-wsl inside
// WSL, mac in the Mac's Linux VM (its desktop app's start script says so in
// MESHLY_HOST_OS), or linux.
func osName() string {
	if os.Getenv("MESHLY_HOST_OS") == "mac" {
		return "mac"
	}
	switch {
	case runtime.GOOS == "darwin":
		return "mac"
	case runtime.GOOS == "linux":
		if b, err := os.ReadFile("/proc/version"); err == nil && strings.Contains(strings.ToLower(string(b)), "microsoft") {
			return "windows-wsl"
		}
	}
	return runtime.GOOS
}

func meminfo() (totalMB, availMB int) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		kb, _ := strconv.Atoi(fields[1])
		switch fields[0] {
		case "MemTotal:":
			totalMB = kb / 1024
		case "MemAvailable:":
			availMB = kb / 1024
		}
	}
	return
}

func cpuTimes() (busy, total uint64) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0
	}
	line := strings.SplitN(string(b), "\n", 2)[0] // "cpu  user nice system idle iowait irq softirq steal ..."
	fields := strings.Fields(line)
	for i, f := range fields[1:] {
		v, _ := strconv.ParseUint(f, 10, 64)
		total += v
		if i != 3 && i != 4 { // idle, iowait
			busy += v
		}
	}
	return
}
