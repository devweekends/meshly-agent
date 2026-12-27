package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The tests' internet: the names a sandbox's filter looks up come from a
// table, and a website's public address (a real one, never dialed) leads to
// a test server on loopback, by port.
const (
	testPublic4 = "93.184.215.14"
	testPublic6 = "2606:2800:21f:cb07:6820:80da:af6b:8b2c"
)

type fakeNet struct {
	n                           *sandboxNet
	http, https, dnsTCP, dnsUDP string // the filter's sockets

	mu      sync.Mutex
	sites   map[int]string      // port: the test server dialed instead
	names   map[string][]string // name: its addresses; not here: no such name
	dialed  []string
	lookups map[string]int
}

// newFakeNet starts a sandbox's filter on loopback with allow; tweak, when
// given, changes it before it starts.
func newFakeNet(t *testing.T, allow []string, tweak func(*sandboxNet)) *fakeNet {
	t.Helper()
	f := &fakeNet{sites: map[int]string{}, lookups: map[string]int{}, names: map[string][]string{
		"pypi.org":        {testPublic6, testPublic4, testPublic4},
		"example.com":     {testPublic4},
		"www.example.com": {testPublic4},
		"evil.com":        {testPublic4},
		"private.org":     {"10.1.2.3", "192.168.7.7", "127.0.0.1", "169.254.169.254", "100.64.0.9", "::1", "fd00::1"},
	}}
	n := newSandboxNet("sbx_test", netip.MustParseAddr(sandboxHostIP), allow, nil)
	n.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lookups[host]++
		if host == "flaky.org" {
			return nil, &net.DNSError{Err: "server misbehaving", Name: host, IsTemporary: true}
		}
		list, ok := f.names[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		var out []netip.Addr
		for _, s := range list {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
	n.dial = func(ctx context.Context, addr string) (net.Conn, error) {
		ap := netip.MustParseAddrPort(addr)
		f.mu.Lock()
		f.dialed = append(f.dialed, addr)
		site := f.sites[int(ap.Port())]
		f.mu.Unlock()
		if site == "" {
			return nil, errors.New("connection refused")
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", site)
	}
	if tweak != nil {
		tweak(n)
	}
	listen := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l80, l443, l53 := listen(), listen(), listen()
	u53, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.http, f.https, f.dnsTCP, f.dnsUDP = l80.Addr().String(), l443.Addr().String(), l53.Addr().String(), u53.LocalAddr().String()
	n.serve(l80, l443, l53, u53)
	f.n = n
	t.Cleanup(n.close)
	return f
}

func (f *fakeNet) site(port int, addr string) {
	f.mu.Lock()
	f.sites[port] = addr
	f.mu.Unlock()
}

func (f *fakeNet) dials() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.dialed)
}

// client is a program in the sandbox: each connection goes to the filter,
// where the filter's name server sends it.
func (f *fakeNet) client(conf *tls.Config) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			to := f.http
			if _, port, _ := net.SplitHostPort(addr); port == "443" {
				to = f.https
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", to)
		},
		TLSClientConfig:   conf,
		DisableKeepAlives: true,
	}}
}

func (f *fakeNet) openConns() (mine, theirs int) {
	f.n.mu.Lock()
	defer f.n.mu.Unlock()
	for _, m := range f.n.open {
		if m {
			mine++
		} else {
			theirs++
		}
	}
	return mine, theirs
}

// --- the name server

func dnsQuery(t *testing.T, id uint16, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatal(err)
	}
	msg, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

type dnsReply struct {
	h   dnsmessage.Header
	q   []dnsmessage.Question
	a   []string
	ttl []uint32
}

func readDNS(t *testing.T, msg []byte) dnsReply {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(msg); err != nil {
		t.Fatalf("the answer: %v", err)
	}
	r := dnsReply{h: m.Header, q: m.Questions}
	for _, rr := range m.Answers {
		a, ok := rr.Body.(*dnsmessage.AResource)
		if !ok {
			t.Fatalf("an answer that isn't A: %v", rr)
		}
		r.a = append(r.a, netip.AddrFrom4(a.A).String())
		r.ttl = append(r.ttl, rr.Header.TTL)
	}
	return r
}

func TestSandboxNetNameServer(t *testing.T) {
	f := newFakeNet(t, []string{"pypi.org", "*.example.com", "private.org", "flaky.org"}, nil)
	ctx := context.Background()
	ask := func(name string, typ dnsmessage.Type) dnsReply {
		t.Helper()
		out := f.n.answerDNS(ctx, dnsQuery(t, 7, name, typ))
		if out == nil {
			t.Fatalf("%s: no answer", name)
		}
		return readDNS(t, out)
	}

	// A name on the list that exists: the filter's own address.
	r := ask("PyPI.org.", dnsmessage.TypeA)
	if r.h.RCode != dnsmessage.RCodeSuccess || r.h.ID != 7 || !r.h.Response || !r.h.RecursionDesired || !r.h.RecursionAvailable ||
		!slices.Equal(r.a, []string{sandboxHostIP}) || r.ttl[0] != 30 || len(r.q) != 1 || r.q[0].Name.String() != "PyPI.org." {
		t.Fatalf("pypi.org A: %+v", r)
	}
	// Other kinds of query for it: no error, nothing (programs use IPv4).
	for _, typ := range []dnsmessage.Type{dnsmessage.TypeAAAA, dnsmessage.TypeMX, 65 /* HTTPS */} {
		if r := ask("pypi.org.", typ); r.h.RCode != dnsmessage.RCodeSuccess || len(r.a) != 0 {
			t.Fatalf("pypi.org %v: %+v", typ, r)
		}
	}
	if r := ask("www.example.com.", dnsmessage.TypeA); r.h.RCode != dnsmessage.RCodeSuccess || len(r.a) != 1 {
		t.Fatalf("www.example.com A: %+v", r)
	}
	for _, c := range []struct{ name, why string }{
		{"evil.com.", "not on the list"},
		{"example.com.", "*.example.com is under it, not it"},
		{"nope.example.com.", "on the list, but no such name"},
		{"private.org.", "on the list, but only private addresses"},
		{"1.2.3.4.", "an address, not a name"},
		{"localhost.", "one label"},
	} {
		if r := ask(c.name, dnsmessage.TypeA); r.h.RCode != dnsmessage.RCodeNameError || len(r.a) != 0 {
			t.Errorf("%s (%s): %+v", c.name, c.why, r)
		}
	}
	// A lookup that failed for a while: try again, and it is tried again.
	for range 2 {
		if r := ask("flaky.org.", dnsmessage.TypeA); r.h.RCode != dnsmessage.RCodeServerFailure {
			t.Fatalf("flaky.org: %+v", r)
		}
	}
	f.mu.Lock()
	lookups := maps.Clone(f.lookups)
	f.mu.Unlock()
	if lookups["pypi.org"] != 1 || lookups["flaky.org"] != 2 || lookups["evil.com"] != 0 {
		t.Fatalf("lookups: %v (pypi.org once: kept; flaky.org each time; evil.com never)", lookups)
	}
	// Turned away, for the report: names not on the list and names with only
	// private addresses; not names that don't exist.
	if got := f.n.blockedNames(); !slices.Equal(got, []string{"evil.com", "example.com", "private.org"}) {
		t.Fatalf("blocked: %q", got)
	}

	// What isn't a query gets no answer; a query without a question, or of
	// another kind, an error.
	resp := dnsQuery(t, 9, "pypi.org.", dnsmessage.TypeA)
	resp[2] |= 0x80 // QR: a response
	if f.n.answerDNS(ctx, resp) != nil || f.n.answerDNS(ctx, []byte{1, 2, 3}) != nil {
		t.Fatal("answered what isn't a query")
	}
	header := func(h dnsmessage.Header) []byte {
		b := dnsmessage.NewBuilder(nil, h)
		msg, err := b.Finish()
		if err != nil {
			t.Fatal(err)
		}
		return msg
	}
	if r := readDNS(t, f.n.answerDNS(ctx, header(dnsmessage.Header{ID: 3}))); r.h.RCode != dnsmessage.RCodeFormatError || r.h.ID != 3 {
		t.Fatalf("no question: %+v", r)
	}
	if r := readDNS(t, f.n.answerDNS(ctx, header(dnsmessage.Header{ID: 4, OpCode: 2}))); r.h.RCode != dnsmessage.RCodeNotImplemented {
		t.Fatalf("a status query: %+v", r)
	}

	// Over UDP and TCP, as a sandbox asks.
	uc, err := net.Dial("udp4", f.dnsUDP)
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	uc.SetDeadline(time.Now().Add(5 * time.Second))
	uc.Write(dnsQuery(t, 11, "pypi.org.", dnsmessage.TypeA))
	buf := make([]byte, 1500)
	nr, err := uc.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if r := readDNS(t, buf[:nr]); r.h.ID != 11 || !slices.Equal(r.a, []string{sandboxHostIP}) {
		t.Fatalf("over UDP: %+v", r)
	}
	tc, err := net.Dial("tcp4", f.dnsTCP)
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	tc.SetDeadline(time.Now().Add(5 * time.Second))
	for i, c := range []struct {
		name string
		code dnsmessage.RCode
	}{{"evil.com.", dnsmessage.RCodeNameError}, {"www.example.com.", dnsmessage.RCodeSuccess}} {
		q := dnsQuery(t, uint16(20+i), c.name, dnsmessage.TypeA)
		tc.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(q))), q...))
		var size [2]byte
		if _, err := io.ReadFull(tc, size[:]); err != nil {
			t.Fatal(err)
		}
		msg := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(tc, msg); err != nil {
			t.Fatal(err)
		}
		if r := readDNS(t, msg); r.h.ID != uint16(20+i) || r.h.RCode != c.code {
			t.Fatalf("over TCP, %s: %+v", c.name, r)
		}
	}
}

// --- websites

func TestSandboxNetJoinsWebsitesByName(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s %s %s", r.Method, r.Host, r.URL.Path, body)
	}))
	defer site.Close()
	f := newFakeNet(t, []string{"pypi.org", "private.org", "*.example.com"}, nil)
	f.site(80, site.Listener.Addr().String())
	c := f.client(nil)
	call := func(req *http.Request) (int, string) {
		t.Helper()
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", req.URL, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	get := func(url string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", url, nil)
		return call(req)
	}

	if code, body := get("http://pypi.org/simple/"); code != 200 || body != "GET pypi.org /simple/ " {
		t.Fatalf("pypi.org: %d %q", code, body)
	}
	// The name with its port and in capitals; a body after the head.
	req, _ := http.NewRequest("POST", "http://PyPI.org:80/upload", strings.NewReader("hello, website"))
	if code, body := call(req); code != 200 || body != "POST PyPI.org:80 /upload hello, website" {
		t.Fatalf("a POST: %d %q", code, body)
	}
	// The filter dialed the website's public address, IPv4 first, on port 80.
	if got := f.dials(); len(got) != 2 || got[0] != testPublic4+":80" || got[1] != testPublic4+":80" {
		t.Fatalf("dialed %q", got)
	}

	for _, c := range []struct {
		url  string
		code int
		says string
	}{
		{"http://evil.com/", 403, "evil.com is not on this sandbox's list"},
		{"http://example.com/", 403, "example.com is not on this sandbox's list"},
		{"http://1.2.3.4/", 403, "by name, not by address"},
		{"http://[2606:4700::1111]/", 403, "by name, not by address"},
		{"http://private.org/", 502, "only private addresses"},
		{"http://nope.example.com/", 502, "no such website"},
	} {
		if code, body := get(c.url); code != c.code || !strings.Contains(body, c.says) {
			t.Errorf("%s: %d %q; want %d saying %q", c.url, code, body, c.code, c.says)
		}
	}
	if got := f.dials(); len(got) != 2 {
		t.Fatalf("dialed %q: nothing more should have been", got)
	}

	// The filter is no proxy.
	conn, err := net.Dial("tcp4", f.http)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT pypi.org:443 HTTP/1.1\r\nHost: pypi.org:443\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != 405 {
		t.Fatalf("CONNECT: %v, %v", resp, err)
	}

	if got := f.n.blockedNames(); !slices.Equal(got, []string{"evil.com", "example.com", "private.org"}) {
		t.Fatalf("blocked: %q", got)
	}
}

func TestSandboxNetKeepsTLSEndToEnd(t *testing.T) {
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "secure %s %s %v", r.Host, r.URL.Path, r.TLS.ServerName)
	}))
	defer site.Close()
	f := newFakeNet(t, []string{"example.com"}, nil)
	f.site(443, site.Listener.Addr().String())

	// The test server's certificate is for example.com: the program checks
	// it as it would the real website's, through the filter.
	conf := site.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	c := f.client(conf)
	resp, err := c.Get("https://example.com/login")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "secure example.com /login example.com" {
		t.Fatalf("https://example.com: %d %q", resp.StatusCode, body)
	}

	// Another name: closed before it reaches any website.
	if _, err := c.Get("https://www.example.com/"); err == nil {
		t.Fatal("www.example.com got through")
	}
	// By address, with no server name: closed.
	raw, err := net.Dial("tcp4", f.https)
	if err != nil {
		t.Fatal(err)
	}
	tc := tls.Client(raw, &tls.Config{InsecureSkipVerify: true})
	tc.SetDeadline(time.Now().Add(5 * time.Second))
	if err := tc.Handshake(); err == nil {
		t.Fatal("a client hello without a server name got through")
	}
	tc.Close()
	// What isn't TLS: closed.
	raw, _ = net.Dial("tcp4", f.https)
	raw.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(raw, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if n, err := raw.Read(make([]byte, 10)); n != 0 || err == nil {
		t.Fatalf("plain HTTP on 443: %d, %v", n, err)
	}
	raw.Close()

	if got := f.dials(); !slices.Equal(got, []string{testPublic4 + ":443"}) {
		t.Fatalf("dialed %q", got)
	}
	if got := f.n.blockedNames(); !slices.Equal(got, []string{"www.example.com"}) {
		t.Fatalf("blocked: %q", got)
	}
}

// A client hello with an encrypted client hello extension goes through as it
// is, to the name it shows: Chromium puts a decoy one in every hello.
func TestSandboxNetPassesAClientHelloAsItIs(t *testing.T) {
	up, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := up.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		b, _ := readClientHelloBytes(c)
		got <- b
		c.Write([]byte("server bytes"))
	}()
	f := newFakeNet(t, []string{"example.com"}, nil)
	f.site(443, up.Addr().String())
	hello := clientHello("example.com", true)
	c, err := net.Dial("tcp4", f.https)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.Write(hello)
	select {
	case b := <-got:
		if !bytes.Equal(b, hello) {
			t.Fatalf("the website got %x, not the hello sent", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hello never reached the website")
	}
	buf := make([]byte, 64)
	if n, err := io.ReadAtLeast(c, buf, len("server bytes")); err != nil || string(buf[:n]) != "server bytes" {
		t.Fatalf("the website's answer: %q, %v", buf[:n], err)
	}
}

// readClientHelloBytes reads one TLS record as it came.
func readClientHelloBytes(r io.Reader) ([]byte, error) {
	hdr := make([]byte, 5)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return nil, err
	}
	body := make([]byte, binary.BigEndian.Uint16(hdr[3:]))
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return append(hdr, body...), nil
}

// clientHello makes a client hello in one record that names sni, with an
// encrypted client hello extension when ech.
func clientHello(sni string, ech bool) []byte {
	var exts []byte
	if sni != "" {
		name := append([]byte{0}, binary.BigEndian.AppendUint16(nil, uint16(len(sni)))...)
		name = append(name, sni...)
		list := append(binary.BigEndian.AppendUint16(nil, uint16(len(name))), name...)
		exts = append(exts, 0, 0)
		exts = binary.BigEndian.AppendUint16(exts, uint16(len(list)))
		exts = append(exts, list...)
	}
	exts = append(exts, 0x00, 0x2b, 0, 3, 2, 3, 4) // supported_versions: TLS 1.3
	if ech {
		exts = append(exts, 0xfe, 0x0d, 0, 6, 0, 1, 2, 3, 4, 5)
	}
	body := []byte{3, 3}
	body = append(body, make([]byte, 32)...) // random
	body = append(body, 0)                   // session id
	body = append(body, 0, 2, 0x13, 0x01)    // cipher suites
	body = append(body, 1, 0)                // compression methods
	body = binary.BigEndian.AppendUint16(body, uint16(len(exts)))
	body = append(body, exts...)
	hs := append([]byte{1, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	return append([]byte{0x16, 3, 1, byte(len(hs) >> 8), byte(len(hs))}, hs...)
}

func record(b []byte) []byte {
	return append([]byte{0x16, 3, 1, byte(len(b) >> 8), byte(len(b))}, b...)
}

func TestReadClientHello(t *testing.T) {
	// One from Go's TLS.
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go tls.Client(a, &tls.Config{ServerName: "pypi.org", InsecureSkipVerify: true}).Handshake()
	b.SetDeadline(time.Now().Add(5 * time.Second))
	raw, sni, err := readClientHello(b)
	if err != nil || sni != "pypi.org" || raw[0] != 0x16 {
		t.Fatalf("Go's client hello: %q, %v", sni, err)
	}
	// The same hello in two records, and in three.
	hs := raw[5:]
	for _, cuts := range [][]int{{40}, {3, 90}} {
		var in []byte
		prev := 0
		for _, cut := range append(cuts, len(hs)) {
			in = append(in, record(hs[prev:cut])...)
			prev = cut
		}
		got, sni, err := readClientHello(bytes.NewReader(in))
		if err != nil || sni != "pypi.org" || !bytes.Equal(got, in) {
			t.Fatalf("in records cut at %v: %q, %v", cuts, sni, err)
		}
	}
	if _, sni, err := readClientHello(bytes.NewReader(clientHello("public.example", true))); err != nil || sni != "public.example" {
		t.Fatalf("with an encrypted client hello extension: %q, %v", sni, err)
	}
	if _, sni, err := readClientHello(bytes.NewReader(clientHello("", false))); err != nil || sni != "" {
		t.Fatalf("without a name: %q, %v", sni, err)
	}
	serverHello := clientHello("pypi.org", false)
	serverHello[5] = 2
	badList := clientHello("pypi.org", false)
	badList[5+4+2+32+1+4+2+2+4+1]++ // the server name list's length
	for name, in := range map[string][]byte{
		"plain HTTP":       []byte("GET / HTTP/1.1\r\nHost: pypi.org\r\n\r\n"),
		"a server hello":   serverHello,
		"cut short":        clientHello("pypi.org", false)[:30],
		"an empty record":  {0x16, 3, 1, 0, 0},
		"a bad name list":  badList,
		"an alert":         {0x15, 3, 3, 0, 2, 2, 40},
		"nothing":          {},
		"a huge handshake": record([]byte{1, 0xff, 0xff, 0xff}),
	} {
		if _, _, err := readClientHello(bytes.NewReader(in)); err == nil {
			t.Errorf("%s: read as a client hello", name)
		}
	}
}

func TestReadHTTPHead(t *testing.T) {
	read := func(in string) ([]byte, string, error) {
		a, b := net.Pipe()
		defer b.Close()
		go func() {
			a.Write([]byte(in))
			a.Close()
		}()
		b.SetDeadline(time.Now().Add(5 * time.Second))
		return readHTTPHead(b)
	}
	in := "GET /x HTTP/1.1\r\nHost: Example.com:8080\r\nUser-Agent: t\r\n\r\n"
	raw, host, err := read(in)
	if err != nil || host != "Example.com" || !strings.HasPrefix(string(raw), in) {
		t.Fatalf("got %q, %q, %v", raw, host, err)
	}
	if _, _, err := read("CONNECT pypi.org:443 HTTP/1.1\r\nHost: pypi.org:443\r\n\r\n"); !errors.Is(err, errProxyRequest) {
		t.Fatalf("CONNECT: %v", err)
	}
	if _, _, err := read("\x16\x03\x01 not http\r\n\r\n"); err == nil {
		t.Fatal("read TLS as HTTP")
	}
	if _, _, err := read("GET / HTTP/1.1\r\nX: " + strings.Repeat("a", sandboxNetHeadMax) + "\r\n\r\n"); err == nil {
		t.Fatal("read a head past its limit")
	}
}

// --- limits

func TestSandboxNetLimitsConnectionsOpenAtOnce(t *testing.T) {
	f := newFakeNet(t, []string{"pypi.org"}, func(n *sandboxNet) { n.limits.maxConns = 2 })
	var held []net.Conn
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	for range 2 { // open, saying nothing yet
		c, err := net.Dial("tcp4", f.http)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	eventually(t, "two connections open", func() bool { m, _ := f.openConns(); return m == 2 })
	closedAtOnce := func() bool {
		c, err := net.Dial("tcp4", f.http)
		if err != nil {
			return true
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Read(make([]byte, 1))
		return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || strings.Contains(fmt.Sprint(err), "reset")
	}
	if !closedAtOnce() {
		t.Fatal("a third connection stayed open")
	}
	held[0].Close()
	held = held[1:]
	eventually(t, "one connection open", func() bool { m, _ := f.openConns(); return m == 1 })
	c, err := net.Dial("tcp4", f.http)
	if err != nil {
		t.Fatal(err)
	}
	held = append(held, c)
	c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a connection with room for it: %v", err)
	}
}

func TestSandboxNetLimitsNewConnectionsASecond(t *testing.T) {
	f := newFakeNet(t, []string{"pypi.org"}, func(n *sandboxNet) { n.conns = newBucket(0.001, 2) })
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer site.Close()
	f.site(80, site.Listener.Addr().String())
	c := f.client(nil)
	for i := range 3 {
		resp, err := c.Get("http://pypi.org/")
		if i < 2 {
			if err != nil {
				t.Fatalf("connection %d: %v", i+1, err)
			}
			resp.Body.Close()
		} else if err == nil {
			resp.Body.Close()
			t.Fatal("a third connection in a burst of two got through")
		}
	}
}

func TestSandboxNetLimitsBytes(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 1<<20)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(big) }))
	defer site.Close()
	f := newFakeNet(t, []string{"pypi.org"}, func(n *sandboxNet) { n.limits.maxBytes = 64 << 10 })
	f.site(80, site.Listener.Addr().String())
	c := f.client(nil)
	resp, err := c.Get("http://pypi.org/big")
	if err == nil {
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if n >= int64(len(big)) {
			t.Fatalf("read all %d bytes past a limit of 64 KiB", n)
		}
	}
	// Once it is all used: refused, saying why.
	resp, err = c.Get("http://pypi.org/again")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 429 || !strings.Contains(string(body), "all the internet it may") {
		t.Fatalf("after the limit: %d %q", resp.StatusCode, body)
	}
}

func TestSandboxNetLimitsBytesASecond(t *testing.T) {
	body := bytes.Repeat([]byte("y"), 300<<10)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer site.Close()
	f := newFakeNet(t, []string{"pypi.org"}, func(n *sandboxNet) { n.bytes = newBucket(200<<10, 50<<10) })
	f.site(80, site.Listener.Addr().String())
	start := time.Now()
	resp, err := f.client(nil).Get("http://pypi.org/")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	// 300 KiB at 200 KiB a second after 50 KiB at once: over a second.
	if took := time.Since(start); n != int64(len(body)) || took < time.Second {
		t.Fatalf("%d bytes in %s", n, took)
	}
}

// --- changes

func TestSandboxNetSetAllowAndClose(t *testing.T) {
	hold := make(chan struct{})
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-hold // an answer that never ends
	}))
	defer site.Close()
	defer close(hold)
	f := newFakeNet(t, []string{"pypi.org"}, nil)
	f.site(80, site.Listener.Addr().String())
	ctx := context.Background()
	if r := readDNS(t, f.n.answerDNS(ctx, dnsQuery(t, 1, "evil.com.", dnsmessage.TypeA))); r.h.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("evil.com before: %+v", r)
	}
	f.n.setAllow([]string{"pypi.org", "evil.com"})
	if r := readDNS(t, f.n.answerDNS(ctx, dnsQuery(t, 2, "evil.com.", dnsmessage.TypeA))); r.h.RCode != dnsmessage.RCodeSuccess || len(r.a) != 1 {
		t.Fatalf("evil.com after: %+v", r)
	}

	// A connection under way ends when the filter closes.
	conn, err := net.Dial("tcp4", f.http)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /stream HTTP/1.1\r\nHost: evil.com\r\n\r\n")
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	if line, err := br.ReadString('\n'); err != nil || !strings.Contains(line, "200") {
		t.Fatalf("the answer began %q, %v", line, err)
	}
	eventually(t, "both ends tracked", func() bool { m, o := f.openConns(); return m == 1 && o == 1 })
	f.n.close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, br); err != nil && !strings.Contains(err.Error(), "reset") {
		t.Fatalf("after close: %v", err)
	}
	if _, err := net.DialTimeout("tcp4", f.http, time.Second); err == nil {
		t.Fatal("the filter still listens after close")
	}
	f.n.close() // twice: nothing
}

func TestTurnAwayKeepsTheLastNamesNewestLast(t *testing.T) {
	var told int
	n := newSandboxNet("sbx_test", netip.MustParseAddr(sandboxHostIP), nil, func() { told++ })
	var names []string
	for i := range sandboxNetBlocked + 5 {
		names = append(names, fmt.Sprintf("site%d.example", i))
		n.turnAway(names[i], "not on its list")
	}
	if got := n.blockedNames(); !slices.Equal(got, names[5:]) {
		t.Fatalf("blocked: %q", got)
	}
	n.turnAway(names[10], "not on its list") // again: newest now
	want := append(slices.Clone(names[5:10]), names[11:]...)
	want = append(want, names[10])
	if got := n.blockedNames(); !slices.Equal(got, want) {
		t.Fatalf("blocked after a repeat: %q", got)
	}
	if told != 1 || n.turned != int64(len(names)+1) {
		t.Fatalf("told %d times (once in two seconds), turned away %d", told, n.turned)
	}
}

// A name the new list allows is no longer reported as turned away: the
// caller added it. The others stay, in their order.
func TestSetAllowForgetsTurnedAwayNamesItAllowsNow(t *testing.T) {
	n := newSandboxNet("sbx_test", netip.MustParseAddr(sandboxHostIP), []string{"example.com"}, nil)
	for _, host := range []string{"www.wikipedia.org", "evil.com", "upload.wikimedia.org", "wikipedia.org"} {
		n.turnAway(host, "not on its list")
	}
	n.setAllow([]string{"example.com", "*.wikipedia.org", "*.wikimedia.org"})
	if got := n.blockedNames(); !slices.Equal(got, []string{"evil.com", "wikipedia.org"}) {
		t.Fatalf("blocked: %q", got)
	}
	n.setAllow([]string{"*"})
	if got := n.blockedNames(); len(got) != 0 {
		t.Fatalf("blocked with every website: %q", got)
	}
}

// --- addresses

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		testPublic4:       true,
		testPublic6:       true,
		"8.8.8.8":         true,
		"1.1.1.1":         true,
		"10.0.0.1":        false,
		"172.16.5.4":      false,
		"192.168.1.1":     false,
		"127.0.0.1":       false,
		"0.0.0.0":         false,
		"169.254.169.254": false, // a cloud's metadata
		"100.64.0.1":      false, // shared, and Meshly's private network
		"192.0.0.8":       false,
		"198.18.0.1":      false,
		"203.0.113.5":     false,
		"240.0.0.1":       false,
		"255.255.255.255": false,
		"224.0.0.1":       false,
		"::1":             false,
		"::":              false,
		"fe80::1":         false,
		"fd00::1":         false,
		"ff02::1":         false,
		"::ffff:10.0.0.1": false,
		"::ffff:8.8.8.8":  true,
		"64:ff9b::a00:1":  false, // NAT64 of 10.0.0.1
		"2002:a00:1::":    false, // 6to4 of 10.0.0.1
		"2001:0:a00:1::":  false, // Teredo
		"2001:db8::1":     false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
	// One of this machine's own addresses is never a website's.
	machineAddrs.mu.Lock()
	machineAddrs.addrs, machineAddrs.at = map[netip.Addr]bool{netip.MustParseAddr("8.8.4.4"): true}, time.Now()
	machineAddrs.mu.Unlock()
	defer func() {
		machineAddrs.mu.Lock()
		machineAddrs.addrs = nil
		machineAddrs.mu.Unlock()
	}()
	if publicAddr(netip.MustParseAddr("8.8.4.4")) {
		t.Error("this machine's own address counts as a website's")
	}
}

func TestResolveKeepsPublicAddressesIPv4First(t *testing.T) {
	f := newFakeNet(t, []string{"*"}, nil)
	ctx := context.Background()
	for range 3 {
		addrs, err := f.n.resolve(ctx, "pypi.org")
		if err != nil || len(addrs) != 2 || addrs[0].String() != testPublic4 || addrs[1].String() != testPublic6 {
			t.Fatalf("pypi.org: %v, %v", addrs, err)
		}
	}
	if _, err := f.n.resolve(ctx, "private.org"); !errors.Is(err, errPrivateOnly) {
		t.Fatalf("private.org: %v", err)
	}
	if _, err := f.n.resolve(ctx, "nowhere.example"); !errors.Is(err, errNoSuchHost) {
		t.Fatalf("nowhere.example: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookups["pypi.org"] != 1 {
		t.Fatalf("pypi.org looked up %d times", f.lookups["pypi.org"])
	}
}

func TestBucket(t *testing.T) {
	b := newBucket(1, 3)
	for i := range 3 {
		if !b.take() {
			t.Fatalf("take %d of a burst of 3", i+1)
		}
	}
	if b.take() {
		t.Fatal("a fourth take")
	}
	d := newBucket(1000, 1000).debt(1500)
	if d < 400*time.Millisecond || d > 600*time.Millisecond {
		t.Fatalf("debt of 500 at 1000 a second: %s", d)
	}
	if d := newBucket(1000, 1000).debt(10); d != 0 {
		t.Fatalf("no debt: %s", d)
	}
}
