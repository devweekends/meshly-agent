package agent

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

const testEgressToken = "egress-token-0123456789abcdef"

// fakeGateway is a gateway's proxy (gateway/proxy.go) as a sandbox's filter
// sees it: TLS with a certificate of its own, CONNECT with the sandbox's
// token, then the bytes to the website it names (a test server, by port).
type fakeGateway struct {
	addr, pin string
	ln        net.Listener

	mu     sync.Mutex
	asked  []string          // "host:port", each CONNECT with the right token
	sites  map[int]string    // port: the test server it connects to
	refuse map[string]string // name: the Meshly-Reason it answers
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	ca, err := loadSandboxCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.leaf("meshly-gateway")
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{*cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	g := &fakeGateway{addr: ln.Addr().String(), pin: certPin(leaf.RawSubjectPublicKeyInfo), ln: ln,
		sites: map[int]string{}, refuse: map[string]string{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go g.handle(c)
		}
	}()
	return g
}

func (g *fakeGateway) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Header.Get("Proxy-Authorization") != "Bearer "+testEgressToken {
		io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nMeshly-Reason: token\r\nContent-Length: 0\r\n\r\n")
		return
	}
	host, ps, _ := net.SplitHostPort(req.RequestURI)
	port, _ := strconv.Atoi(ps)
	g.mu.Lock()
	g.asked = append(g.asked, req.RequestURI)
	site, reason := g.sites[port], g.refuse[host]
	g.mu.Unlock()
	if reason != "" {
		fmt.Fprintf(c, "HTTP/1.1 403 Forbidden\r\nMeshly-Reason: %s\r\nContent-Length: 0\r\n\r\n", reason)
		return
	}
	up, err := net.Dial("tcp4", site)
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer up.Close()
	io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	go io.Copy(up, br)
	io.Copy(c, up)
}

func (g *fakeGateway) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.asked)
}

func (g *fakeGateway) egress() *proto.LabEgress {
	return &proto.LabEgress{Gateway: g.addr, Pin: g.pin, Token: testEgressToken, Address: "203.0.113.7"}
}

// With a fixed outgoing address, the gateway makes every connection: plain
// HTTP and HTTPS alike, by name, and nothing leaves from the machine.
func TestSandboxEgressGoesThroughItsGateway(t *testing.T) {
	g := newFakeGateway(t)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "plain "+r.Host)
	}))
	defer plain.Close()
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "tls "+r.Host)
	}))
	defer site.Close()
	g.sites[80], g.sites[443] = plain.Listener.Addr().String(), site.Listener.Addr().String()
	f := newFakeNet(t, []string{"example.com", "www.example.com"}, func(n *sandboxNet) { n.setEgress(g.egress()) })

	get := func(c *http.Client, url, want string) {
		t.Helper()
		resp, err := c.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(b) != want {
			t.Errorf("%s: %d %q", url, resp.StatusCode, b)
		}
	}
	get(f.client(nil), "http://example.com/", "plain example.com")
	get(f.client(site.Client().Transport.(*http.Transport).TLSClientConfig.Clone()), "https://www.example.com/", "tls www.example.com")
	if got := g.seen(); !slices.Equal(got, []string{"example.com:80", "www.example.com:443"}) {
		t.Errorf("the gateway was asked for %q", got)
	}
	if d := f.dials(); len(d) > 0 {
		t.Errorf("the machine connected itself: %q", d)
	}
}

// Without its gateway, a sandbox with a fixed address has no internet: its
// connections never go out from the machine instead.
func TestSandboxEgressFailsClosed(t *testing.T) {
	g := newFakeGateway(t)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "reached") }))
	defer plain.Close()
	g.sites[80] = plain.Listener.Addr().String()
	f := newFakeNet(t, []string{"example.com"}, nil)
	f.site(80, plain.Listener.Addr().String()) // what the machine would reach on its own

	down, _ := net.Listen("tcp4", "127.0.0.1:0")
	downAddr := down.Addr().String()
	down.Close()
	for _, c := range []struct {
		name   string
		egress proto.LabEgress
		says   string
	}{
		{"not ready yet", proto.LabEgress{Token: testEgressToken}, "isn't ready yet"},
		{"another certificate", proto.LabEgress{Gateway: g.addr, Pin: "c29tZXRoaW5nIGVsc2U=", Token: testEgressToken}, "gateway"},
		{"a token it doesn't know", proto.LabEgress{Gateway: g.addr, Pin: g.pin, Token: "wrong"}, "407"},
		{"out of reach", proto.LabEgress{Gateway: downAddr, Pin: g.pin, Token: testEgressToken}, "gateway"},
	} {
		f.n.setEgress(&c.egress)
		resp, err := f.client(nil).Get("http://example.com/")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(b), c.says) {
			t.Errorf("%s: %d %q", c.name, resp.StatusCode, b)
		}
	}
	if d := f.dials(); len(d) > 0 {
		t.Errorf("the machine connected itself: %q", d)
	}

	// The gateway says the name has only private addresses: turned away.
	f.n.setEgress(g.egress())
	g.mu.Lock()
	g.refuse["example.com"] = "private"
	g.mu.Unlock()
	resp, err := f.client(nil).Get("http://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	f.n.mu.Lock()
	blocked := slices.Clone(f.n.blocked)
	f.n.mu.Unlock()
	if resp.StatusCode != http.StatusBadGateway || !slices.Contains(blocked, "example.com") {
		t.Errorf("a private-only name: %d, turned away %q", resp.StatusCode, blocked)
	}

	// Back to the machine's own internet (nil): it connects itself again.
	f.n.setEgress(nil)
	resp, err = f.client(nil).Get("http://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || len(f.dials()) != 1 {
		t.Errorf("on the machine's own internet: %d, %q", resp.StatusCode, f.dials())
	}
}

// An API key's calls (decision 0063) go through the gateway too.
func TestSandboxKeysGoThroughTheGateway(t *testing.T) {
	g := newFakeGateway(t)
	site := keySite(t)
	g.sites[443] = site.Listener.Addr().String()
	f, ca := keyNet(t, site)
	f.n.setEgress(g.egress())
	req, _ := http.NewRequest("GET", "https://example.com/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	got, _ := getSeen(t, f.client(trusting(ca)), req)
	if got.Auth != "Bearer "+testKey.Value {
		t.Errorf("the website saw %q", got.Auth)
	}
	if s := g.seen(); !slices.Equal(s, []string{"example.com:443"}) {
		t.Errorf("the gateway was asked for %q", s)
	}
}

func TestInternetKeyCountsTheGateway(t *testing.T) {
	allow := []string{"example.com"}
	a := internetKey(allow, nil, &proto.LabEgress{Gateway: "gw:443", Pin: "p", Token: "t"})
	if a == internetKey(allow, nil, nil) || a == internetKey(allow, nil, &proto.LabEgress{Gateway: "gw:443", Pin: "p", Token: "t2"}) ||
		a != internetKey(allow, nil, &proto.LabEgress{Gateway: "gw:443", Pin: "p", Token: "t"}) {
		t.Error("a new gateway or token went unnoticed")
	}
	e := proto.LabEgress{Gateway: "gw:443", Token: "secret-token"}
	if strings.Contains(internetKey(allow, nil, &e), "secret-token") || strings.Contains(fmt.Sprint(e), "secret-token") {
		t.Error("the token shows")
	}
}
