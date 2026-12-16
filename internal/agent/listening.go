package agent

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Which ports an app really listens on (decision 0032). The deploy form only
// has what the image declares (EXPOSE), which an app may not follow. Once a
// copy runs, its machine can see the truth: the kernel lists every listening
// socket of the container's network in /proc/<pid>/net/tcp and tcp6 of any of
// its processes. This reads those files from the machine, so nothing is needed
// inside the container (many images have no shell, no cat, no ss).

// procRoot is /proc; tests point it at a folder of their own.
var procRoot = "/proc"

// maxListen keeps a report small: an app listening on more is unusual.
const maxListen = 20

// listening returns the ports pid's network namespace listens on, each once,
// lowest first. A port counts as loopback only when every socket on it is.
func listening(pid int) ([]proto.ListenPort, error) {
	dir := filepath.Join(procRoot, strconv.Itoa(pid), "net")
	loopback := map[int]bool{}
	var read int
	for _, f := range []string{"tcp", "tcp6"} {
		file, err := os.Open(filepath.Join(dir, f))
		if err != nil {
			continue // no IPv6 in this namespace, say
		}
		read++
		sc := bufio.NewScanner(file)
		sc.Scan() // the header
		for sc.Scan() {
			port, lo, ok := listenLine(sc.Text())
			if !ok {
				continue
			}
			if was, seen := loopback[port]; seen {
				loopback[port] = was && lo
			} else {
				loopback[port] = lo
			}
		}
		file.Close()
	}
	if read == 0 {
		return nil, os.ErrNotExist
	}
	out := make([]proto.ListenPort, 0, len(loopback))
	for p, lo := range loopback {
		out = append(out, proto.ListenPort{Port: p, Loopback: lo})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	if len(out) > maxListen {
		out = out[:maxListen]
	}
	return out, nil
}

// listenLine reads one line of /proc/net/tcp{,6}:
//
//	sl  local_address rem_address   st ...
//	 0: 0100007F:1F90 00000000:0000 0A ...
//
// st 0A is LISTEN. The address is hex in the kernel's byte order: IPv4 as one
// little-endian word, IPv6 as four.
func listenLine(line string) (port int, loopback, ok bool) {
	f := strings.Fields(line)
	if len(f) < 4 || f[3] != "0A" {
		return 0, false, false
	}
	addr, hexPort, found := strings.Cut(f[1], ":")
	if !found {
		return 0, false, false
	}
	p, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil || p == 0 {
		return 0, false, false
	}
	switch len(addr) {
	case 8: // IPv4: 127.x.x.x is 7F in the last byte, read first here
		return int(p), strings.HasSuffix(addr, "7F"), true
	case 32: // IPv6: ::1, or ::ffff:127.x.x.x
		return int(p), addr == "00000000000000000000000001000000" ||
			(strings.HasPrefix(addr, "0000000000000000FFFF0000") && strings.HasSuffix(addr, "7F")), true
	}
	return 0, false, false
}
