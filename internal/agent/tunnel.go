package agent

import (
	"context"
	"io"
	"log"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andydunstall/piko/client"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Tunnels keeps one Piko tunnel per app this machine serves (a primary copy of
// a service). Each is an outbound WebSocket to the Piko server's upstream port,
// opened with Piko's Go library inside the agent: no separate processes. Piko
// sends each visitor's request for the app down it as a stream, many streams
// multiplexed over the one connection (yamux), and the agent forwards every
// stream to the container's port on 127.0.0.1.
//
// The Piko token lists the apps this machine may serve and expires (10 minutes
// by default); every sync brings a fresh one. Piko checks a token only when a
// tunnel connects, and closes the connection itself once that token expires,
// so a token cannot be swapped on an open tunnel: the tunnel is renewed
// instead, a while before its token runs out (renewBefore), about every 6
// minutes. The token is short on purpose: it is what stops a machine that has
// left the pool, or that ignores the control plane, from serving an app for
// long after it should have stopped.
//
// A renewal is make-before-break, so visitors see neither a gap nor an error:
//
//  1. the new tunnel connects. Piko now has two connections for the app and
//     sends requests to them in turn (round robin), both of which serve;
//  2. the old one serves on until it has no request in flight (renewDrain at
//     most), so a long upload or download on it is not cut;
//  3. the old one's connection is closed outright (Shutdown), and Piko drops
//     it from its list at once.
//
// Step 3 is the subtle one. Piko's own forwarder (client.ListenAndForward)
// closes a tunnel with Close, which only tells the server "no new streams" (a
// yamux GoAway) and leaves the connection open. The server does not drop such
// a connection until it fails to open a stream on it, and the visitor whose
// request that was gets a 502 ("gone"), or until the token expires minutes
// later. With a renewal every 6 minutes, each app lost a request every 6
// minutes. So the agent takes the streams from Piko's listener and forwards
// them itself (forward), which lets it call the listener's Shutdown.
//
// Shutdown has a cost Close did not: it resets the requests still on the
// connection. Hence the drain in step 2, and a short one too when an app is
// no longer wanted here (it moved, or a redeploy replaced this copy): the
// tunnel serves on while its requests finish (goneDrain at most), then shuts,
// and the reconciler removes the container only after that (its drainFor).
//
// Piko 0.10.1 has no way to take a connection off its list without either
// failing one request (Close) or cutting those in flight (Shutdown); the
// drains make the second rare: only a request still running when the drain
// runs out, or one Piko hands over in the moment between the last check and
// the Shutdown, is cut.
type Tunnels struct {
	URL string // Piko upstream URL, e.g. https://tunnel.example.com

	traffic trafficMeter // what visitors asked each app, between readings (traffic.go)

	mu sync.Mutex
	m  map[string]*tunnel // the current tunnel of each app; a renewed one's old tunnel is not here
}

type tunnel struct {
	endpoint string
	port     int
	tokenExp int64              // the token's expiry, Unix seconds like the JWT's exp
	cancel   context.CancelFunc // stops the tunnel: shuts its connection to Piko
	up       atomic.Bool        // connected to Piko
	active   atomic.Int64       // streams (requests) being forwarded right now
	done     chan struct{}      // closed once the tunnel accepts no more streams
}

// renewBefore: a tunnel whose token expires sooner than this is renewed. It
// leaves time for the new tunnel to connect, and for the old one to drain,
// before Piko would close the old one itself.
const renewBefore = 4 * time.Minute

// renewDrain: how long a renewed tunnel's old connection may go on serving, to
// finish the requests it has in flight. Piko keeps sending it new ones too
// meanwhile (it is still on Piko's list until it is shut), so under steady
// traffic it may never be idle; after renewDrain it is shut anyway, cutting
// what it still carries. Well within renewBefore, so the old token is still
// valid all the while.
const renewDrain = 30 * time.Second

// goneDrain: the same for the tunnel of an app no longer wanted here. Short,
// and below the reconciler's drainFor (2 s), after which the container itself
// is removed: past that, its requests could not finish anyway.
const goneDrain = 1500 * time.Millisecond

// dialApp: how long a stream may wait for the app's port to accept it.
const dialApp = 5 * time.Second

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

// stop shuts the tunnel's connection to Piko, and with it every request still
// on it. It waits a moment for the tunnel to finish, so a tunnel opened next
// for the same app does not race with it.
func (t *tunnel) stop() {
	t.cancel()
	select {
	case <-t.done:
	case <-time.After(3 * time.Second):
	}
}

// retire shuts t once it has no request in flight, or once limit has passed,
// whichever comes first; until then it serves on.
//
// For a renewal, next is t's successor, and the wait for t's requests starts
// only once next is connected: until then t is all the app has. If next stops
// first, t is shut at once: next stops (before connecting, or while t drains)
// only when its app is no longer wanted here (moved, port changed, agent
// leaving) or when Piko refused its token, and the next Sync then opens a
// fresh tunnel. For an app no longer wanted, next is nil.
//
// If t ends by itself meanwhile (Piko closed it when its token expired),
// there is nothing left to do.
func (t *tunnel) retire(next *tunnel, limit time.Duration) {
	var nextDone <-chan struct{} // nil (never ready in a select) without a successor
	if next != nil {
		nextDone = next.done
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for next != nil && !next.up.Load() {
		select {
		case <-nextDone:
			t.stop()
			return
		case <-t.done:
			return
		case <-tick.C:
		}
	}
	deadline := time.Now().Add(limit)
	for t.active.Load() > 0 && time.Now().Before(deadline) {
		select {
		case <-nextDone:
			t.stop()
			return
		case <-t.done:
			return
		case <-tick.C:
		}
	}
	// Between the check above and the shutdown, Piko may still hand t a new
	// stream; that request is cut. The window is a moment, against the 502
	// that every renewal cost before.
	if n := t.active.Load(); n > 0 {
		log.Printf("tunnel %s: closing a connection with %d request(s) still in flight", t.endpoint, n)
	}
	t.stop()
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
			go tn.retire(nil, goneDrain)
			delete(ts.m, ep)
			log.Printf("tunnel %s: closed", ep)
		case port != tn.port || !tn.alive():
			// Shut at once: a dead tunnel has nothing to drain, and a port that
			// changed belongs to a container that was replaced.
			go tn.stop()
			delete(ts.m, ep)
			log.Printf("tunnel %s: reopening", ep)
		case renewDue(tn.tokenExp, tokenExp, now) && token != "":
			next := ts.start(ep, port, token, tokenExp)
			ts.m[ep] = next
			go tn.retire(next, renewDrain)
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

// start opens a tunnel in the background and forwards each stream Piko sends
// down it to the app, until the tunnel is stopped or its connection fails for
// good.
func (ts *Tunnels) start(ep string, port int, token string, exp int64) *tunnel {
	ctx, cancel := context.WithCancel(context.Background())
	tn := &tunnel{endpoint: ep, port: port, tokenExp: exp, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(tn.done) // deferred first, so it runs last: once done is closed, up is false
		u, err := url.Parse(ts.URL)
		if err != nil {
			log.Printf("tunnel %s: bad Piko URL %q: %v", ep, ts.URL, err)
			return
		}
		up := &client.Upstream{URL: u, Token: token, MaxReconnectBackoff: 5 * time.Second}
		// Listen returns once connected. While Piko cannot be reached it keeps
		// trying (backing off up to 5 s) until ctx is cancelled; a token Piko
		// refuses is not tried again.
		ln, err := up.Listen(ctx, ep)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("tunnel %s: %v", ep, err)
			}
			return
		}
		tn.up.Store(true)
		defer tn.up.Store(false)
		// Stopping shuts the connection, not just the listener (see Tunnels).
		// That also ends Accept below, and resets the streams still open on it.
		go func() {
			<-ctx.Done()
			ln.Shutdown()
		}()
		addr := "127.0.0.1:" + strconv.Itoa(port)
		for {
			// After network trouble, Accept reconnects by itself, with the token
			// this tunnel was opened with, and carries on. It fails once the
			// tunnel is shut, or when that token is refused (it has expired):
			// then this tunnel is done, and the next Sync opens a new one with a
			// fresh token.
			stream, err := ln.Accept()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("tunnel %s: %v", ep, err)
				}
				return
			}
			tn.active.Add(1)
			go func() {
				defer tn.active.Add(-1)
				forward(stream, addr, ep, &ts.traffic)
			}()
		}
	}()
	return tn
}

// forward carries one stream (one visitor's connection, through Piko) to the
// app's port and back, until either side closes. It then closes both, as Piko's
// own forwarder does: an exchange ends when one side closes, and the other
// must not be left hanging. If the app's port does not answer, the stream is
// closed and Piko answers the visitor with a 502. Both directions are also
// read on the side, to count requests (traffic.go); the bytes pass unchanged.
func forward(stream net.Conn, addr, ep string, m *trafficMeter) {
	defer stream.Close()
	app, err := net.DialTimeout("tcp", addr, dialApp)
	if err != nil {
		if m != nil {
			m.refused(ep)
		}
		return
	}
	defer app.Close()
	asked, answers := newTap(), newTap()
	if m != nil {
		go meterHTTP(m, ep, asked.reader(), answers.reader())
	} else {
		asked.close()
		answers.close()
	}
	ended := make(chan struct{}, 2) // room for both copies, so the later one never blocks
	go func() {
		io.Copy(app, io.TeeReader(stream, asked)) // the request, and anything else the visitor sends
		asked.close()
		ended <- struct{}{}
	}()
	go func() {
		io.Copy(stream, io.TeeReader(app, answers)) // the answer
		answers.close()
		ended <- struct{}{}
	}()
	<-ended // the deferred closes then end the other copy too
}

// TakeTraffic hands over what visitors asked each app (by endpoint) since the
// last call.
func (ts *Tunnels) TakeTraffic() map[string]proto.Traffic { return ts.traffic.take() }

// Up reports whether the app's tunnel is connected: visitors can reach it.
// While Piko's library reconnects after network trouble, it still says so.
func (ts *Tunnels) Up(ep string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	tn := ts.m[ep]
	return tn != nil && tn.up.Load()
}

// StopAll shuts every tunnel at once. A renewed tunnel's old one, still
// draining, follows: its successor is stopped here, so retire shuts it.
func (ts *Tunnels) StopAll() {
	ts.mu.Lock()
	all := ts.m
	ts.m = map[string]*tunnel{}
	ts.mu.Unlock()
	for _, tn := range all {
		tn.stop()
	}
}
