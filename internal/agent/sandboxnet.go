package agent

// An agent sandbox's internet (decision 0049): a filter in the agent between
// a sandbox and the websites it may reach.
//
// Every sandbox has a network namespace of its own on this machine with one
// TAP device in it, the other end of the sandbox's network card
// (labguest/sandbox_net.go), and nothing else: no route out, no bridge, no
// address. A sandbox with the internet gets one address in it, the
// filter's, where the filter listens: a name server on port 53, and ports 80
// and 443. The sandbox sees no other address and has no default route.
//
//   - The name server answers a name the sandbox may reach (its allow list,
//     proto.InternetAllows) with the filter's own address, once the name is
//     found to exist and to have a public address. Any other name gets "no
//     such name"; only A queries get an answer, so programs use IPv4.
//   - On port 443 the filter reads the TLS client hello for the server name;
//     on port 80, the HTTP request's Host. It checks the name again (a
//     program may connect without asking the name server), looks it up
//     itself, and joins the connection to that website from the machine,
//     byte for byte: TLS stays end to end, the filter never sees inside it.
//   - Never to a private, shared, loopback, link-local or reserved address,
//     nor one of this machine's own (publicAddr): a sandbox can't reach the
//     owner's home network, the machine's services, or a cloud's metadata.
//   - Limits per sandbox: connections open at once and made a second, name
//     queries a second, bytes a second, bytes in all (sandboxNetLimits).
//   - A website the sandbox has an API key for (decision 0063) is the one
//     exception to "the filter never sees inside": there it answers the TLS
//     itself and adds the key to each request (sandboxkeys.go).
//   - A sandbox with a fixed outgoing address (decision 0064) has every
//     connection made by its gateway instead of from the machine
//     (sandboxegress.go): the filter checks the name as ever, then asks the
//     gateway, which looks it up and connects from its own address.
//
// The list keeps a sandbox to the names it shows, not to what a website's
// servers do with them: a CDN that serves one name's connection as another
// site's (domain fronting, or an encrypted client hello made with keys the
// program brought; the name server never hands those keys out) is a way
// around it. The filter lets a hello's encrypted client hello extension
// through (Chromium puts a decoy one in every hello) and joins the name the
// hello shows. What it never does is reach a private address (decision 0049).
//
// The sockets are made in the sandbox's namespace (inNetns) and used from
// the agent's goroutines; the filter's own connections out are made in the
// machine's namespace, through its internet. What the sandbox reached is
// logged once per website, what was turned away once per name, and the last
// names turned away go in its report, for the API to show (Blocked).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

const (
	// sandboxTAP is the TAP device in every sandbox's network namespace,
	// and in its template's while the template is made: a snapshot opens
	// its network card's device by name when it is restored.
	sandboxTAP = "ccsb0"
	sandboxMAC = "02:cc:5b:00:00:02"
	// sandboxHostIP is the filter's address, on the TAP; the sandbox's card
	// is sandboxGuestNet's.
	sandboxHostIP = "10.66.0.1"

	sandboxNetHelloWait = 10 * time.Second // for a client hello or a request's head
	sandboxNetDialWait  = 10 * time.Second // for a website to answer
	sandboxNetIdle      = 10 * time.Minute // a connection quiet both ways this long is closed
	sandboxNetBlocked   = 20               // names turned away kept for the report
	sandboxNetLogLines  = 200              // websites reached and names turned away logged per sandbox, at most
	sandboxNetDNSBusy   = 64               // name queries answered at once
	sandboxNetCacheTTL  = time.Minute
	sandboxNetCacheMiss = 30 * time.Second
	sandboxNetCacheMax  = 4096
	sandboxNetHeadMax   = 64 << 10 // an HTTP request's head
	sandboxNetHelloMax  = 64 << 10 // a TLS client hello
)

// sandboxGuestNet is a sandbox's network card, as its guest agent sets it.
var sandboxGuestNet = labguest.NetConfig{Iface: "eth0", Address: "10.66.0.2/24", DNS: sandboxHostIP}

// sandboxNetLimits bound one sandbox's internet.
type sandboxNetLimits struct {
	maxConns            int     // connections the sandbox has open at once
	connRate, connBurst float64 // new connections a second, after a burst
	dnsRate, dnsBurst   float64 // name queries a second, after a burst
	byteRate, byteBurst float64 // bytes a second, both ways together, after a burst
	maxBytes            int64   // bytes in all, both ways, over the sandbox's life
}

var defaultSandboxNetLimits = sandboxNetLimits{maxConns: 256, connRate: 20, connBurst: 200, dnsRate: 100, dnsBurst: 400,
	byteRate: 10 << 20, byteBurst: 32 << 20, maxBytes: 10 << 30}

var (
	errNoSuchHost  = errors.New("no such website")
	errPrivateOnly = errors.New("it has only private addresses")
)

// sandboxNet is one sandbox's filter.
type sandboxNet struct {
	id     string
	answer netip.Addr // what names are answered with: the filter's own address
	limits sandboxNetLimits
	notify func() // the names turned away changed (the agent's report)

	// How names are looked up, websites dialed, and which addresses count as
	// public: the machine's, except in tests.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	dial   func(ctx context.Context, addr string) (net.Conn, error)
	public func(netip.Addr) bool

	conns, queries, bytes *bucket
	used                  atomic.Int64 // bytes so far
	made                  atomic.Int64 // connections joined so far
	done                  chan struct{}
	dnsBusy               chan struct{}

	mu       sync.Mutex
	allow    []string // replaced, never changed in place
	closed   bool
	lns      []io.Closer
	open     map[net.Conn]bool // true: the sandbox's side, which counts against maxConns
	cache    map[string]dnsEntry
	blocked  []string // newest last
	turned   int64
	visited  map[string]bool
	logged   int
	notified time.Time

	// A sandbox's API keys (sandboxkeys.go, decision 0063): the keys, the
	// machine's authority that signs for their hosts, and, in tests, the
	// authorities the websites' certificates are checked against (nil: the
	// machine's).
	secrets    []proto.LabSecret // replaced, never changed in place
	keysLogged map[string]bool
	ca         *sandboxCA
	upRoots    *x509.CertPool

	// egress: its gateway, which its internet leaves from (sandboxegress.go,
	// decisions 0064, 0081); nil, only in tests now: this machine's internet
	// (internetFor gives none without a gateway).
	egress *gatewayEgress
}

type dnsEntry struct {
	addrs []netip.Addr // public, IPv4 first
	err   error        // errNoSuchHost or errPrivateOnly
	until time.Time
}

func newSandboxNet(id string, answer netip.Addr, allow []string, notify func()) *sandboxNet {
	l := defaultSandboxNetLimits
	d := net.Dialer{Timeout: sandboxNetDialWait, KeepAlive: 30 * time.Second}
	return &sandboxNet{id: id, answer: answer, limits: l, notify: notify,
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial:   func(ctx context.Context, addr string) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) },
		public: publicAddr,
		conns:  newBucket(l.connRate, l.connBurst), queries: newBucket(l.dnsRate, l.dnsBurst), bytes: newBucket(l.byteRate, l.byteBurst),
		done: make(chan struct{}), dnsBusy: make(chan struct{}, sandboxNetDNSBusy),
		allow: allow, open: map[net.Conn]bool{}, cache: map[string]dnsEntry{}, visited: map[string]bool{}}
}

// --- the sandbox's namespace

// makeSandboxNetNS makes a sandbox's network namespace (or its template's,
// while it is made): its TAP, which its machine's user opens, up, and
// nothing else: no address and no route until the sandbox is given the
// internet (startSandboxNet).
func makeSandboxNetNS(ns string, uid int) error {
	removeNetNS(ns)
	if out, err := exec.Command("ip", "netns", "add", ns).CombinedOutput(); err != nil {
		return fmt.Errorf("ip netns add %s: %v: %s", ns, err, strings.TrimSpace(string(out)))
	}
	for _, args := range [][]string{
		{"tuntap", "add", "dev", sandboxTAP, "mode", "tap", "user", strconv.Itoa(uid)},
		{"link", "set", sandboxTAP, "up"},
		{"link", "set", "lo", "up"},
	} {
		if out, err := exec.Command("ip", append([]string{"-n", ns}, args...)...).CombinedOutput(); err != nil {
			removeNetNS(ns)
			return fmt.Errorf("ip -n %s %s: %v: %s", ns, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// startSandboxNet gives a sandbox the internet: the filter's address on its
// TAP, and the filter listening there, with the sandbox's API keys and the
// machine's authority that signs for their hosts (decision 0063; none: no
// keys).
func startSandboxNet(id, ns string, allow []string, secrets []proto.LabSecret, ca *sandboxCA, egress *proto.LabEgress, notify func()) (*sandboxNet, error) {
	l80, l443, l53, u53, err := listenSandboxNet(ns)
	if err != nil {
		return nil, err
	}
	n := newSandboxNet(id, netip.MustParseAddr(sandboxHostIP), allow, notify)
	if len(secrets) > 0 && ca != nil {
		n.secrets, n.ca = secrets, ca
	}
	n.setEgress(egress)
	n.serve(l80, l443, l53, u53)
	log.Printf("labs: sandbox %s has the internet: %s", id, strings.Join(allow, ", "))
	return n, nil
}

// listenSandboxNet puts the filter's address on a sandbox's TAP and opens
// the filter's sockets on it, in the sandbox's namespace: HTTP, HTTPS, and
// the name server on TCP and UDP.
func listenSandboxNet(ns string) (http80, https443, dnsTCP net.Listener, dnsUDP net.PacketConn, err error) {
	if out, err := exec.Command("ip", "-n", ns, "addr", "replace", sandboxHostIP+"/24", "dev", sandboxTAP).CombinedOutput(); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("the filter's address: %v: %s", err, strings.TrimSpace(string(out)))
	}
	err = inNetns("/run/netns/"+ns, func() error {
		var err error
		if http80, err = net.Listen("tcp4", sandboxHostIP+":80"); err != nil {
			return err
		}
		if https443, err = net.Listen("tcp4", sandboxHostIP+":443"); err != nil {
			return err
		}
		if dnsTCP, err = net.Listen("tcp4", sandboxHostIP+":53"); err != nil {
			return err
		}
		dnsUDP, err = net.ListenPacket("udp4", sandboxHostIP+":53")
		return err
	})
	if err != nil {
		for _, c := range []io.Closer{http80, https443, dnsTCP, dnsUDP} {
			if c != nil { // a nil listener converts to a nil io.Closer
				c.Close()
			}
		}
		return nil, nil, nil, nil, fmt.Errorf("the filter: %w", err)
	}
	return http80, https443, dnsTCP, dnsUDP, nil
}

// --- the filter

// serve starts the filter on its sockets: HTTP, HTTPS, and the name server
// on TCP and UDP.
func (n *sandboxNet) serve(http80, https443, dnsTCP net.Listener, dnsUDP net.PacketConn) {
	n.mu.Lock()
	n.lns = append(n.lns, http80, https443, dnsTCP, dnsUDP)
	n.mu.Unlock()
	go n.acceptLoop(http80, func(c net.Conn) { n.join(c, 80) })
	go n.acceptLoop(https443, func(c net.Conn) { n.join(c, 443) })
	go n.acceptLoop(dnsTCP, n.serveDNSTCP)
	go n.serveDNSUDP(dnsUDP)
}

// setAllow changes what the sandbox may reach; connections it has open stay.
// A name it turned away that the new list allows is no longer reported as
// turned away: the caller added it.
func (n *sandboxNet) setAllow(allow []string) {
	n.mu.Lock()
	changed := !slices.Equal(n.allow, allow)
	n.allow = allow
	if changed {
		n.blocked = slices.DeleteFunc(n.blocked, func(host string) bool { return proto.InternetAllows(allow, host) })
	}
	n.mu.Unlock()
	if changed {
		log.Printf("labs: sandbox %s may now reach: %s", n.id, strings.Join(allow, ", "))
	}
}

func (n *sandboxNet) allowList() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.allow
}

// close takes the sandbox off the internet: the filter stops, and every
// connection it joined ends.
func (n *sandboxNet) close() {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	n.closed = true
	lns, open := n.lns, n.open
	n.open = map[net.Conn]bool{}
	sites, turned := len(n.visited), n.turned
	n.mu.Unlock()
	close(n.done)
	for _, l := range lns {
		l.Close()
	}
	for c := range open {
		c.Close()
	}
	log.Printf("labs: sandbox %s is off the internet: %d connections to %d websites, %.1f MB, %d turned away",
		n.id, n.made.Load(), sites, float64(n.used.Load())/(1<<20), turned)
}

// blockedNames is what the report says the filter turned away: newest last.
func (n *sandboxNet) blockedNames() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.blocked)
}

// track keeps a connection to close with the filter; mine: the sandbox's
// side, which counts against its limit.
func (n *sandboxNet) track(c net.Conn, mine bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return false
	}
	if mine {
		count := 0
		for _, m := range n.open {
			if m {
				count++
			}
		}
		if count >= n.limits.maxConns {
			return false
		}
	}
	n.open[c] = mine
	return true
}

func (n *sandboxNet) untrack(c net.Conn) {
	n.mu.Lock()
	delete(n.open, c)
	n.mu.Unlock()
}

func (n *sandboxNet) acceptLoop(ln net.Listener, handle func(net.Conn)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			select {
			case <-n.done:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond) // out of files, say: try again
			continue
		}
		if !n.conns.take() || !n.track(c, true) {
			c.Close()
			continue
		}
		go func() {
			defer n.untrack(c)
			defer c.Close()
			handle(c)
		}()
	}
}

// turnAway notes a name the filter refused, for the report and the log.
func (n *sandboxNet) turnAway(host, why string) {
	n.mu.Lock()
	n.turned++
	i := slices.Index(n.blocked, host)
	moved := i != len(n.blocked)-1 || i < 0
	if i >= 0 {
		n.blocked = slices.Delete(n.blocked, i, i+1)
	}
	n.blocked = append(n.blocked, host)
	if over := len(n.blocked) - sandboxNetBlocked; over > 0 {
		n.blocked = n.blocked[over:]
	}
	logIt := i < 0 && n.logged < sandboxNetLogLines
	if logIt {
		n.logged++
	}
	tell := moved && time.Since(n.notified) > 2*time.Second
	if tell {
		n.notified = time.Now()
	}
	n.mu.Unlock()
	if logIt {
		log.Printf("labs: sandbox %s: the filter turned away %s (%s)", n.id, host, why)
	}
	if tell && n.notify != nil {
		n.notify()
	}
}

// visit logs the first connection to each website.
func (n *sandboxNet) visit(host string) {
	n.made.Add(1)
	n.mu.Lock()
	first := !n.visited[host] && len(n.visited) < 10000
	if first {
		n.visited[host] = true
	}
	logIt := first && n.logged < sandboxNetLogLines
	if logIt {
		n.logged++
	}
	n.mu.Unlock()
	if logIt {
		log.Printf("labs: sandbox %s reached %s", n.id, host)
	}
}

// resolve looks host up from the machine: its public addresses, IPv4 first.
// "No such name" and "only private addresses" are remembered a while, as
// are the addresses; a failure that may pass is not.
func (n *sandboxNet) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	now := time.Now()
	n.mu.Lock()
	e, ok := n.cache[host]
	n.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.addrs, e.err
	}
	addrs, err := n.lookup(ctx, host)
	if err != nil {
		var de *net.DNSError
		if !errors.As(err, &de) || !de.IsNotFound {
			return nil, err
		}
		e = dnsEntry{err: errNoSuchHost, until: now.Add(sandboxNetCacheMiss)}
	} else {
		e = dnsEntry{until: now.Add(sandboxNetCacheTTL)}
		seen := map[netip.Addr]bool{}
		for _, a := range addrs {
			a = a.Unmap()
			if !seen[a] && n.public(a) {
				seen[a] = true
				e.addrs = append(e.addrs, a)
			}
		}
		slices.SortStableFunc(e.addrs, func(a, b netip.Addr) int {
			switch {
			case a.Is4() == b.Is4():
				return 0
			case a.Is4():
				return -1
			}
			return 1
		})
		switch {
		case len(e.addrs) > 0:
		case len(addrs) == 0:
			e.err = errNoSuchHost
		default:
			e.err, e.until = errPrivateOnly, now.Add(sandboxNetCacheMiss)
		}
	}
	n.mu.Lock()
	if len(n.cache) >= sandboxNetCacheMax {
		n.cache = map[string]dnsEntry{}
	}
	n.cache[host] = e
	n.mu.Unlock()
	return e.addrs, e.err
}

// --- the name server

func (n *sandboxNet) serveDNSUDP(pc net.PacketConn) {
	buf := make([]byte, 2048)
	for {
		nr, addr, err := pc.ReadFrom(buf)
		if err != nil {
			select {
			case <-n.done:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if nr < 12 || !n.queries.take() {
			continue
		}
		select {
		case n.dnsBusy <- struct{}{}:
		default:
			continue // too many at once: dropped, and asked again
		}
		msg := append([]byte(nil), buf[:nr]...)
		go func() {
			defer func() { <-n.dnsBusy }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if out := n.answerDNS(ctx, msg); out != nil {
				pc.WriteTo(out, addr)
			}
		}()
	}
}

// serveDNSTCP answers queries on one TCP connection, each with its length
// first, until it goes quiet.
func (n *sandboxNet) serveDNSTCP(c net.Conn) {
	for {
		c.SetDeadline(time.Now().Add(10 * time.Second))
		var size [2]byte
		if _, err := io.ReadFull(c, size[:]); err != nil {
			return
		}
		msg := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(c, msg); err != nil || len(msg) < 12 || !n.queries.take() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out := n.answerDNS(ctx, msg)
		cancel()
		if out == nil {
			return
		}
		binary.BigEndian.PutUint16(size[:], uint16(len(out)))
		if _, err := c.Write(append(size[:], out...)); err != nil {
			return
		}
	}
}

// answerDNS answers one query (its first question): the filter's address for
// a name the sandbox may reach and that exists with a public address, to an
// A query; nothing (no error) to other queries for such a name; "no such
// name" for any other name. nil: not a query, no answer.
func (n *sandboxNet) answerDNS(ctx context.Context, msg []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(msg)
	if err != nil || h.Response {
		return nil
	}
	resp := dnsmessage.Header{ID: h.ID, Response: true, OpCode: h.OpCode, RecursionDesired: h.RecursionDesired, RecursionAvailable: true}
	q, qerr := p.Question()
	answerA := false
	switch {
	case h.OpCode != 0:
		resp.RCode = dnsmessage.RCodeNotImplemented
	case qerr != nil:
		resp.RCode = dnsmessage.RCodeFormatError
	default:
		host, ok := proto.SandboxHost(q.Name.String())
		switch {
		case !ok || q.Class != dnsmessage.ClassINET:
			resp.RCode = dnsmessage.RCodeNameError
		case !proto.InternetAllows(n.allowList(), host):
			n.turnAway(host, "not on its list")
			resp.RCode = dnsmessage.RCodeNameError
		default:
			_, err := n.resolve(ctx, host)
			switch {
			case errors.Is(err, errNoSuchHost):
				resp.RCode = dnsmessage.RCodeNameError
			case errors.Is(err, errPrivateOnly):
				n.turnAway(host, "it has only private addresses")
				resp.RCode = dnsmessage.RCodeNameError
			case err != nil:
				resp.RCode = dnsmessage.RCodeServerFailure
			default:
				answerA = q.Type == dnsmessage.TypeA
			}
		}
	}
	b := dnsmessage.NewBuilder(make([]byte, 0, 512), resp)
	b.EnableCompression()
	if qerr == nil {
		if b.StartQuestions() != nil || b.Question(q) != nil {
			return nil
		}
	}
	if answerA {
		if b.StartAnswers() != nil {
			return nil
		}
		rh := dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 30}
		if b.AResource(rh, dnsmessage.AResource{A: n.answer.As4()}) != nil {
			return nil
		}
	}
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

// --- websites

// join reads which website a connection on port (80 or 443) asks for and,
// if the sandbox may reach it, joins it to that website.
func (n *sandboxNet) join(c net.Conn, port int) {
	c.SetReadDeadline(time.Now().Add(sandboxNetHelloWait))
	var first []byte
	var name string
	plain := port == 80
	if plain {
		head, host, err := readHTTPHead(c)
		if err != nil {
			if errors.Is(err, errProxyRequest) {
				refuseHTTP(c, http.StatusMethodNotAllowed, "this sandbox's internet filter is not a proxy: connect to websites directly")
			}
			return
		}
		first, name = head, host
	} else {
		hello, sni, err := readClientHello(c)
		if err != nil {
			return
		}
		first, name = hello, sni
	}
	c.SetReadDeadline(time.Time{})
	host, ok := proto.SandboxHost(name)
	switch {
	case !ok:
		if plain {
			refuseHTTP(c, http.StatusForbidden, "this sandbox reaches websites by name, not by address")
		}
		return
	case !proto.InternetAllows(n.allowList(), host):
		n.turnAway(host, "not on its list")
		if plain {
			refuseHTTP(c, http.StatusForbidden, host+" is not on this sandbox's list of websites it may reach")
		}
		return
	case n.used.Load() >= n.limits.maxBytes:
		if plain {
			refuseHTTP(c, http.StatusTooManyRequests, "this sandbox has used all the internet it may")
		}
		return
	}
	if !plain && n.ca != nil {
		// A website the sandbox has a key for: the filter reads its calls
		// and adds the key (sandboxkeys.go).
		if keys := n.keysFor(host); len(keys) > 0 {
			n.used.Add(int64(len(first)))
			n.visit(host)
			n.addKeysOn(c, first, host)
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxNetDialWait)
	up, err := n.dialHost(ctx, host, port)
	cancel()
	if err != nil {
		if errors.Is(err, errPrivateOnly) {
			n.turnAway(host, "it has only private addresses")
		}
		if plain {
			refuseHTTP(c, http.StatusBadGateway, host+" could not be reached: "+err.Error())
		}
		return
	}
	if !n.track(up, false) {
		up.Close()
		return
	}
	defer n.untrack(up)
	defer up.Close()
	n.used.Add(int64(len(first)))
	if _, err := up.Write(first); err != nil {
		return
	}
	n.visit(host)
	n.splice(c, up)
}

// dialHost connects to host's public addresses on port, IPv4 first, four at
// most; or, with a fixed outgoing address, has its gateway do it.
func (n *sandboxNet) dialHost(ctx context.Context, host string, port int) (net.Conn, error) {
	if g := n.egressNow(); g != nil {
		return g.connect(ctx, host, port)
	}
	addrs, err := n.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	var last error = errNoSuchHost
	for i, a := range addrs {
		if i == 4 {
			break
		}
		if !n.public(a) { // checked again: the cache may be older than this machine's addresses
			continue
		}
		c, err := n.dial(ctx, netip.AddrPortFrom(a, uint16(port)).String())
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// splice copies both ways until both ends are done, within the sandbox's
// limits. Quiet both ways for sandboxNetIdle, the connection ends.
func (n *sandboxNet) splice(c, up net.Conn) {
	extend := func() {
		t := time.Now().Add(sandboxNetIdle)
		c.SetReadDeadline(t)
		up.SetReadDeadline(t)
	}
	extend()
	ended := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		defer func() { ended <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			nr, err := src.Read(buf)
			if nr > 0 {
				if n.used.Add(int64(nr)) > n.limits.maxBytes {
					c.Close()
					up.Close()
					return
				}
				if d := n.bytes.debt(nr); d > 0 {
					select {
					case <-time.After(d):
					case <-n.done:
						return
					}
				}
				extend()
				if _, werr := dst.Write(buf[:nr]); werr != nil {
					c.Close()
					up.Close()
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					if cw, ok := dst.(interface{ CloseWrite() error }); ok {
						cw.CloseWrite() // the other way may still carry an answer
						return
					}
				}
				c.Close()
				up.Close()
				return
			}
		}
	}
	go pipe(up, c)
	go pipe(c, up)
	<-ended
	<-ended
}

// --- what a connection asks for

var errProxyRequest = errors.New("a proxy's request")

// readHTTPHead reads an HTTP request's head and returns every byte read so
// far (the head, and any of the body that came with it) and its Host,
// without a port.
func readHTTPHead(c net.Conn) ([]byte, string, error) {
	var got bytes.Buffer
	br := bufio.NewReaderSize(io.TeeReader(io.LimitReader(c, sandboxNetHeadMax), &got), 4096)
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil, "", err
	}
	if req.Method == http.MethodConnect {
		return nil, "", errProxyRequest
	}
	host := req.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return got.Bytes(), host, nil
}

// refuseHTTP answers a plain HTTP request the filter won't join, so the
// sandbox's program says why.
func refuseHTTP(c net.Conn, code int, msg string) {
	body := msg + "\n"
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		code, http.StatusText(code), len(body), body)
}

// readClientHello reads a TLS client hello, in one record or several, and
// returns its bytes and its server name ("" if it names none).
func readClientHello(r io.Reader) (raw []byte, sni string, err error) {
	var hs []byte
	for len(raw) < sandboxNetHelloMax {
		var hdr [5]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, "", err
		}
		size := int(binary.BigEndian.Uint16(hdr[3:]))
		if hdr[0] != 0x16 || hdr[1] != 3 || size == 0 || size > 16384+2048 {
			return nil, "", errors.New("not a TLS handshake")
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, "", err
		}
		raw = append(append(raw, hdr[:]...), body...)
		hs = append(hs, body...)
		if len(hs) >= 4 {
			if hs[0] != 1 {
				return nil, "", errors.New("not a client hello")
			}
			need := 4 + (int(hs[1])<<16 | int(hs[2])<<8 | int(hs[3]))
			if need > sandboxNetHelloMax {
				return nil, "", errors.New("the client hello is too long")
			}
			if len(hs) >= need {
				sni, err = parseClientHello(hs[4:need])
				return raw, sni, err
			}
		}
	}
	return nil, "", errors.New("the client hello is too long")
}

// parseClientHello reads a client hello's body for its server name.
func parseClientHello(b []byte) (sni string, err error) {
	short := errors.New("a short client hello")
	skip := func(n int) bool {
		if len(b) < n {
			return false
		}
		b = b[n:]
		return true
	}
	vec := func(lenBytes int) ([]byte, bool) {
		if len(b) < lenBytes {
			return nil, false
		}
		n := 0
		for i := 0; i < lenBytes; i++ {
			n = n<<8 | int(b[i])
		}
		if len(b) < lenBytes+n {
			return nil, false
		}
		v := b[lenBytes : lenBytes+n]
		b = b[lenBytes+n:]
		return v, true
	}
	if !skip(2 + 32) { // version, random
		return "", short
	}
	for _, lb := range []int{1, 2, 1} { // session id, cipher suites, compression methods
		if _, ok := vec(lb); !ok {
			return "", short
		}
	}
	if len(b) == 0 {
		return "", nil // no extensions
	}
	exts, ok := vec(2)
	if !ok {
		return "", short
	}
	for len(exts) >= 4 {
		typ := binary.BigEndian.Uint16(exts)
		size := int(binary.BigEndian.Uint16(exts[2:]))
		if len(exts) < 4+size {
			return "", short
		}
		data := exts[4 : 4+size]
		exts = exts[4+size:]
		if typ != 0x0000 { // server_name: a list of (type, name)
			continue
		}
		if len(data) < 2 {
			return "", short
		}
		list := data[2:]
		if len(list) != int(binary.BigEndian.Uint16(data)) {
			return "", short
		}
		for len(list) >= 3 {
			nt, nl := list[0], int(binary.BigEndian.Uint16(list[1:]))
			if len(list) < 3+nl {
				return "", short
			}
			if nt == 0 && sni == "" {
				sni = string(list[3 : 3+nl])
			}
			list = list[3+nl:]
		}
	}
	return sni, nil
}

// --- addresses

// notPublic are the addresses a sandbox never reaches besides those
// netip.Addr knows as private, loopback, link-local or multicast: shared
// (carrier-grade NAT, and Meshly's own private network: 0044), reserved,
// documentation and benchmark ranges, and the IPv6 forms that carry an IPv4
// address inside (NAT64, 6to4, Teredo), which could lead to a private one.
var notPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/32",
		"2001:db8::/32", "2002::/16", "fec0::/10"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// publicAddr reports whether a sandbox may reach a: a public address that
// isn't one of this machine's own.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return !machineAddrs.has(a)
}

// machineAddrs are this machine's own addresses, read again each minute: a
// public address on its own card would otherwise reach its services.
var machineAddrs = &ownAddrs{}

type ownAddrs struct {
	mu    sync.Mutex
	addrs map[netip.Addr]bool
	at    time.Time
}

func (o *ownAddrs) has(a netip.Addr) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.addrs == nil || time.Since(o.at) > time.Minute {
		o.addrs, o.at = map[netip.Addr]bool{}, time.Now()
		if list, err := net.InterfaceAddrs(); err == nil {
			for _, ia := range list {
				if p, err := netip.ParsePrefix(ia.String()); err == nil {
					o.addrs[p.Addr().Unmap()] = true
				}
			}
		}
	}
	return o.addrs[a]
}

// --- limits

// bucket is a token bucket: rate tokens a second, at most burst saved.
type bucket struct {
	mu          sync.Mutex
	rate, burst float64
	tokens      float64
	last        time.Time
}

func newBucket(rate, burst float64) *bucket {
	return &bucket{rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

func (b *bucket) refill() {
	now := time.Now()
	b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	b.last = now
}

// take takes a token if there is one.
func (b *bucket) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// debt takes n tokens, into debt if need be, and says how long until the
// debt is paid: the caller waits that long.
func (b *bucket) debt(n int) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	b.tokens -= float64(n)
	if b.tokens >= 0 {
		return 0
	}
	return time.Duration(-b.tokens / b.rate * float64(time.Second))
}
