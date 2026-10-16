package agent

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// Tunnels keeps one Piko listener per service endpoint on this machine. Each is a
// `piko agent http` process holding an outbound WebSocket to the Piko server's
// upstream port. Piko then sends visitors' requests for the endpoint down it.
type Tunnels struct {
	Bin    string // path to the piko binary
	URL    string // Piko upstream URL, e.g. http://localhost:8001
	LogDir string

	mu sync.Mutex
	m  map[string]*tunnel
}

type tunnel struct {
	cmd      *exec.Cmd
	port     int
	tokenExp int64
	done     chan struct{}
}

func (t *tunnel) alive() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

// Sync makes the running listeners match want (endpoint -> local port). A listener
// is restarted if its process died, its port changed, or its token expires within
// an hour (Piko disconnects tunnels whose token has expired).
func (ts *Tunnels) Sync(want map[string]int, token string, tokenExp int64) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.m == nil {
		ts.m = map[string]*tunnel{}
	}
	soon := time.Now().Add(time.Hour).Unix()
	for ep, tn := range ts.m {
		port, ok := want[ep]
		if !ok || port != tn.port || !tn.alive() || tn.tokenExp < soon {
			stopTunnel(tn)
			delete(ts.m, ep)
			if ok {
				log.Printf("tunnel %s: restarting", ep)
			} else {
				log.Printf("tunnel %s: closed", ep)
			}
		}
	}
	for ep, port := range want {
		if _, ok := ts.m[ep]; ok || token == "" {
			continue
		}
		tn, err := ts.start(ep, port, token, tokenExp)
		if err != nil {
			log.Printf("tunnel %s: %v", ep, err)
			continue
		}
		ts.m[ep] = tn
		log.Printf("tunnel %s: listening via Piko, forwarding to 127.0.0.1:%d", ep, port)
	}
}

func (ts *Tunnels) start(ep string, port int, token string, exp int64) (*tunnel, error) {
	cmd := exec.Command(ts.Bin, "agent", "http", ep, fmt.Sprintf("127.0.0.1:%d", port),
		"--connect.url", ts.URL, "--connect.token", token, "--log.level", "info")
	f, err := os.OpenFile(filepath.Join(ts.LogDir, "tunnel-"+ep+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		cmd.Stdout, cmd.Stderr = f, f
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	tn := &tunnel{cmd: cmd, port: port, tokenExp: exp, done: make(chan struct{})}
	go func() {
		cmd.Wait()
		if f != nil {
			f.Close()
		}
		close(tn.done)
	}()
	return tn, nil
}

func stopTunnel(tn *tunnel) {
	if tn.cmd.Process != nil {
		tn.cmd.Process.Kill()
	}
	select {
	case <-tn.done:
	case <-time.After(3 * time.Second):
	}
}

func (ts *Tunnels) StopAll() {
	ts.Sync(map[string]int{}, "", 0)
}
