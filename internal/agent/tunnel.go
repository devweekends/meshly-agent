package agent

import (
	"context"
	"log"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andydunstall/piko/client"
)

// Tunnels keeps one Piko tunnel per app this machine serves (a primary copy of
// a service). Each is an outbound WebSocket to the Piko server's upstream port,
// opened with Piko's Go library inside the agent: no separate processes. Piko
// sends visitors' requests for the app down it, and they are forwarded to the
// container's port on 127.0.0.1.
//
// The Piko token lists the apps this machine may serve and expires (10 minutes
// by default); every sync brings a fresh one. A tunnel is renewed before its
// token runs out, make-before-break: the new tunnel connects, then the old one
// closes, so visitors see no gap.
type Tunnels struct {
	URL string // Piko upstream URL, e.g. https://tunnel.example.com

	mu sync.Mutex
	m  map[string]*tunnel
}

type tunnel struct {
	endpoint string
	port     int
	tokenExp int64
	cancel   context.CancelFunc
	up       atomic.Bool // connected to Piko
	done     chan struct{}
}

// renewBefore: a tunnel whose token expires sooner than this is renewed.
const renewBefore = 4 * time.Minute

// renewDue says a tunnel's token (have, Unix seconds like the JWT's exp)
// expires within renewBefore and a later one (fresh) is at hand. Compared in
// milliseconds, every token looked about to expire, and each sync (every
// 10 s) swapped the tunnel, which drops the requests in flight.
func renewDue(have, fresh int64, now time.Time) bool {
	return have < now.Add(renewBefore).Unix() && fresh > have
}

func (t *tunnel) alive() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

func (t *tunnel) stop() {
	t.cancel()
	select {
	case <-t.done:
	case <-time.After(3 * time.Second):
	}
}

// Sync makes the tunnels match want (app -> local port). A tunnel is replaced if
// it closed, its port changed, or its token expires within renewBefore; one no
// longer wanted is closed.
func (ts *Tunnels) Sync(want map[string]int, token string, tokenExp int64) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.m == nil {
		ts.m = map[string]*tunnel{}
	}
	now := time.Now()
	for ep, tn := range ts.m {
		port, ok := want[ep]
		switch {
		case !ok:
			go tn.stop()
			delete(ts.m, ep)
			log.Printf("tunnel %s: closed", ep)
		case port != tn.port || !tn.alive():
			go tn.stop()
			delete(ts.m, ep)
			log.Printf("tunnel %s: reopening", ep)
		case renewDue(tn.tokenExp, tokenExp, now) && token != "":
			// Renew: the new tunnel takes over once connected, then the old closes.
			old := ts.start(ep, port, token, tokenExp)
			ts.m[ep] = old
			go func(prev, next *tunnel) {
				for i := 0; i < 100 && !next.up.Load(); i++ {
					time.Sleep(100 * time.Millisecond)
				}
				prev.stop()
			}(tn, old)
			log.Printf("tunnel %s: renewing its token", ep)
		}
	}
	for ep, port := range want {
		if _, ok := ts.m[ep]; ok || token == "" {
			continue
		}
		ts.m[ep] = ts.start(ep, port, token, tokenExp)
		log.Printf("tunnel %s: opening via Piko, forwarding to 127.0.0.1:%d", ep, port)
	}
}

// start opens a tunnel in the background; Piko's library reconnects it after
// network trouble until it is stopped.
func (ts *Tunnels) start(ep string, port int, token string, exp int64) *tunnel {
	ctx, cancel := context.WithCancel(context.Background())
	tn := &tunnel{endpoint: ep, port: port, tokenExp: exp, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(tn.done)
		u, err := url.Parse(ts.URL)
		if err != nil {
			log.Printf("tunnel %s: bad Piko URL %q: %v", ep, ts.URL, err)
			return
		}
		up := &client.Upstream{URL: u, Token: token, MaxReconnectBackoff: 5 * time.Second}
		fwd, err := up.ListenAndForward(ctx, ep, "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("tunnel %s: %v", ep, err)
			}
			return
		}
		tn.up.Store(true)
		go func() { <-ctx.Done(); fwd.Close() }()
		if err := fwd.Wait(); err != nil && ctx.Err() == nil {
			log.Printf("tunnel %s: %v", ep, err)
		}
		tn.up.Store(false)
	}()
	return tn
}

// Up reports whether the app's tunnel is connected: visitors can reach it.
func (ts *Tunnels) Up(ep string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	tn := ts.m[ep]
	return tn != nil && tn.up.Load()
}

func (ts *Tunnels) StopAll() {
	ts.mu.Lock()
	all := ts.m
	ts.m = map[string]*tunnel{}
	ts.mu.Unlock()
	for _, tn := range all {
		tn.stop()
	}
}
