package agent

// A template's build has the internet through the sandboxes' filter (decision
// 0068), never through the machine's own network. A custom template's script
// (packages and build), a Dockerfile's RUN lines, and what Podman downloads
// for them (their images, a Dockerfile's ADD URLs) are chosen by whoever
// makes the template. On the machine's own network they could reach its
// owner's home or office network, the machine's own services, or a cloud's
// metadata address. So each bake gets a network namespace of its own
// (cclab-b…), made as a sandbox's is (makeSandboxNetNS), with the filter in
// it allowing every website, and:
//
//   - Podman runs in that namespace too (nsenter --net), for its pulls, runs
//     and builds. Its loopback is the namespace's, where nothing listens, and
//     the namespace has no route out: whatever Podman fetches goes through
//     the filter's proxy (HTTPS_PROXY and HTTP_PROXY, on the filter's address,
//     port 3128), which takes CONNECT to a name on port 443, or a plain GET
//     to a name on port 80, and joins it as the filter does: looked up from
//     the machine, to a public address only. Go programs skip a proxy for
//     localhost; here localhost is empty.
//   - The build's containers join the same namespace (podman's --network
//     ns:…) with the filter as their name server (--dns) and none of the
//     proxy variables: they reach public websites by name on ports 80 and
//     443 through the filter, as a sandbox does, and nothing else.
//
// The build's limits are wider than a sandbox's (buildNetLimits): an image
// or a model's packages can be gigabytes. The names the filter turned away
// go in the build's error, so its maker sees what the build tried to reach.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// buildProxyPort is the filter's proxy port in a build's namespace.
const buildProxyPort = "3128"

// buildNetLimits bound a build's internet: wider than a sandbox's, since an
// image or a model's packages can be gigabytes.
var buildNetLimits = sandboxNetLimits{maxConns: 512, connRate: 50, connBurst: 500, dnsRate: 200, dnsBurst: 800,
	byteRate: 100 << 20, byteBurst: 256 << 20, maxBytes: 100 << 30}

// buildNet is one bake's network: its namespace, its filter, and its proxy.
type buildNet struct {
	ns     string   // the namespace the build's containers join
	enter  []string // what runs Podman in it (nsenter …); none in tests
	proxy  string   // the filter's proxy, http://ADDRESS:PORT
	filter *sandboxNet
	ln     net.Listener
}

// buildNetNS names a bake's network namespace: cclab-, so a crash's
// leftovers go with the labs' (removeLeftoverNetNS).
func buildNetNS(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "cclab-b" + hex.EncodeToString(sum[:6])
}

// startBuildNet makes a bake's network (name: the bake's container).
func startBuildNet(name string) (*buildNet, error) {
	nsenter, err := exec.LookPath("nsenter")
	if err != nil {
		return nil, errors.New("nsenter isn't installed (util-linux)")
	}
	ns := buildNetNS(name)
	if err := makeSandboxNetNS(ns, 0); err != nil {
		return nil, err
	}
	l80, l443, l53, u53, err := listenSandboxNet(ns)
	if err != nil {
		removeNetNS(ns)
		return nil, err
	}
	var ln net.Listener
	if err := inNetns("/run/netns/"+ns, func() (err error) {
		ln, err = net.Listen("tcp4", net.JoinHostPort(sandboxHostIP, buildProxyPort))
		return err
	}); err != nil {
		for _, c := range []interface{ Close() error }{l80, l443, l53, u53} {
			c.Close()
		}
		removeNetNS(ns)
		return nil, fmt.Errorf("the build's proxy: %w", err)
	}
	f := newSandboxNet("build "+name, netip.MustParseAddr(sandboxHostIP), []string{"*"}, nil)
	f.setLimits(buildNetLimits)
	f.serve(l80, l443, l53, u53)
	go serveBuildProxy(f, ln)
	return &buildNet{ns: ns, enter: []string{nsenter, "--net=/run/netns/" + ns, "--"},
		proxy: "http://" + ln.Addr().String(), filter: f, ln: ln}, nil
}

// setLimits gives a filter that hasn't started other limits.
func (n *sandboxNet) setLimits(l sandboxNetLimits) {
	n.limits = l
	n.conns, n.queries, n.bytes = newBucket(l.connRate, l.connBurst), newBucket(l.dnsRate, l.dnsBurst), newBucket(l.byteRate, l.byteBurst)
}

// runArgs join a podman run or build's containers to the build's network,
// with the filter as their name server and none of Podman's proxy variables
// (their programs reach websites through the filter directly).
func (b *buildNet) runArgs() []string {
	return []string{"--network", "ns:/run/netns/" + b.ns, "--dns", sandboxHostIP, "--http-proxy=false"}
}

// environ is Podman's environment: the machine's, with the build's proxy in
// place of any other.
func (b *buildNet) environ() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HTTPS_PROXY="+b.proxy, "https_proxy="+b.proxy, "HTTP_PROXY="+b.proxy, "http_proxy="+b.proxy)
}

// turnedAway is what the build tried to reach and the filter refused,
// newest last.
func (b *buildNet) turnedAway() []string {
	if b == nil || b.filter == nil {
		return nil
	}
	return b.filter.blockedNames()
}

// close ends the build's network: its proxy, its filter and its namespace.
func (b *buildNet) close() {
	if b == nil || b.filter == nil { // a test's has nothing of its own
		return
	}
	b.ln.Close()
	b.filter.close()
	removeNetNS(b.ns)
}

// buildNetErr adds to a build's failure the names its filter turned away.
func buildNetErr(err error, b *buildNet) error {
	if err == nil || b == nil {
		return err
	}
	if names := b.turnedAway(); len(names) > 0 {
		return fmt.Errorf("%w (its filter turned away: %s; a build reaches only public websites, by name, on ports 80 and 443)", err, strings.Join(names, ", "))
	}
	return err
}

// --- the proxy for Podman's downloads

// serveBuildProxy answers Podman's requests through filter f, which looks
// each name up and joins only a public address.
func serveBuildProxy(f *sandboxNet, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-f.done:
				return
			default:
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if !f.conns.take() || !f.track(c, true) {
			c.Close()
			continue
		}
		go func() {
			defer f.untrack(c)
			defer c.Close()
			proxyOne(f, c)
		}()
	}
}

// proxyOne serves one request: CONNECT name:443, or a plain GET (or HEAD) of
// http://name/… on port 80, sent on with Connection: close.
func proxyOne(f *sandboxNet, c net.Conn) {
	refuse := func(code int, msg string) {
		fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
			code, http.StatusText(code), len(msg)+1, msg+"\n")
	}
	c.SetReadDeadline(time.Now().Add(sandboxNetHelloWait))
	br := bufio.NewReaderSize(c, 4096)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	connect := req.Method == http.MethodConnect
	hostport, want, wantPort := req.Host, "443", 443
	if !connect {
		if req.URL.Scheme != "http" || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
			refuse(http.StatusMethodNotAllowed, "a build's downloads are CONNECT name:443, or GET http://name/")
			return
		}
		hostport, want, wantPort = req.URL.Host, "80", 80
		if _, _, err := net.SplitHostPort(hostport); err != nil {
			hostport = net.JoinHostPort(hostport, "80")
		}
	}
	name, port, err := net.SplitHostPort(hostport)
	if err != nil {
		refuse(http.StatusBadRequest, "no website named")
		return
	}
	host, ok := proto.SandboxHost(name)
	switch {
	case !ok:
		f.turnAway(hostport, "not a website's name")
		refuse(http.StatusForbidden, "a build reaches websites by name, not by address")
		return
	case port != want:
		f.turnAway(net.JoinHostPort(host, port), "not port "+want)
		refuse(http.StatusForbidden, "a build's downloads go only to port 443 (HTTPS) or 80 (HTTP)")
		return
	case f.used.Load() >= f.limits.maxBytes:
		refuse(http.StatusTooManyRequests, "this build has used all the internet it may")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxNetDialWait)
	up, err := f.dialHost(ctx, host, wantPort)
	cancel()
	if err != nil {
		if errors.Is(err, errPrivateOnly) {
			f.turnAway(host, "it has only private addresses")
			refuse(http.StatusForbidden, host+" has only private addresses: a build reaches only public websites")
			return
		}
		refuse(http.StatusBadGateway, host+" could not be reached: "+err.Error())
		return
	}
	if !f.track(up, false) {
		up.Close()
		return
	}
	defer f.untrack(up)
	defer up.Close()
	c.SetReadDeadline(time.Time{})
	if connect {
		if _, err := c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			return
		}
	} else {
		// To the website as its own request, one only: the client's next
		// one, to whichever website, comes on a new connection.
		for k := range req.Header {
			if strings.HasPrefix(strings.ToLower(k), "proxy-") {
				req.Header.Del(k)
			}
		}
		req.Header.Set("Connection", "close")
		req.Close = true
		if err := req.Write(up); err != nil {
			return
		}
	}
	// What the client sent after its request (its TLS hello, often) is in
	// the reader's buffer: it goes first.
	if n := br.Buffered(); n > 0 {
		first, _ := br.Peek(n)
		f.used.Add(int64(n))
		if _, err := up.Write(first); err != nil {
			return
		}
	}
	f.visit(host)
	f.splice(c, up)
}

// --- a bake's Podman

// bakePodman runs Podman for one bake: its pulls, runs and builds in the
// bake's network, made the first time one of them needs it; the rest (an
// image's checks, create, commit, export) as they are.
type bakePodman struct {
	m    *labManager
	name string // the bake's container
	net  *buildNet
}

func (p *bakePodman) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	if len(args) > 0 && (args[0] == "pull" || args[0] == "run" || args[0] == "build") {
		if p.net == nil {
			open := startBuildNet
			if p.m.openBuildNet != nil {
				open = p.m.openBuildNet
			}
			b, err := open(p.name)
			if err != nil {
				return nil, fmt.Errorf("the build's network: %w", err)
			}
			p.net = b
		}
		if args[0] != "pull" {
			args = append(append([]string{args[0]}, p.net.runArgs()...), args[1:]...)
		}
		argv := append(append(append([]string(nil), p.net.enter...), p.m.podman), args...)
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = p.net.environ()
		return cmd, nil
	}
	return exec.CommandContext(ctx, p.m.podman, args...), nil
}

// run runs Podman and answers its output, trimmed.
func (p *bakePodman) run(args ...string) (string, error) {
	return p.runCtx(context.Background(), args...)
}

func (p *bakePodman) runCtx(ctx context.Context, args ...string) (string, error) {
	cmd, err := p.command(ctx, args...)
	if err != nil {
		return err.Error(), err
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// failed adds what the build's filter turned away to a failure.
func (p *bakePodman) failed(err error) error { return buildNetErr(err, p.net) }

func (p *bakePodman) close() { p.net.close() }
