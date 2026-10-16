package agent

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"fyp/internal/proto"
)

// Host reporter: measures the whole machine (the owner's programs included) from
// /proc, and works out how much is free for new work after keeping a reserve for
// the owner. Linux only, which is where the agent runs (WSL2 on Windows).
type HostReporter struct {
	ReserveMemMB int // 0 = automatic: the larger of 512 MB and 10% of RAM

	mu        sync.Mutex
	lastBusy  uint64
	lastTotal uint64
	last      proto.HostReport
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
	reserveCPU := cores * 100 // keep 10% of the CPU for the owner
	r.FreeCPUMilli = max(0, int((100-r.CPUBusyPct)/100*float64(cores*1000))-reserveCPU)
	r.FreeMemMB = max(0, avail-h.Reserve(total))
	h.last = r
	return r
}

func (h *HostReporter) Last() proto.HostReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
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
