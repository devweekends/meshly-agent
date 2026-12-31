package agent

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// A build's proxy (decision 0068): Podman's downloads reach a public website
// by name, on port 443 end to end or as a plain GET on port 80, and nothing
// else.
func TestBuildProxy(t *testing.T) {
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "blob %s %s", r.Host, r.URL.Path)
	}))
	defer site.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "file %s %s %s proxy-auth=%q", r.Host, r.RequestURI, r.Header.Get("Connection"), r.Header.Get("Proxy-Authorization"))
	}))
	defer plain.Close()
	f := newFakeNet(t, []string{"*"}, func(n *sandboxNet) { n.setLimits(buildNetLimits) })
	f.site(443, site.Listener.Addr().String())
	f.site(80, plain.Listener.Addr().String())
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveBuildProxy(f.n, ln)
	proxy := "http://" + ln.Addr().String()

	// As Podman does: HTTPS through the proxy, the certificate checked as
	// the real registry's would be.
	tr := site.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = func(*http.Request) (*url.URL, error) { return url.Parse(proxy) }
	c := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	resp, err := c.Get("https://example.com/v2/library/ubuntu/blobs/sha256:1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "blob example.com /v2/library/ubuntu/blobs/sha256:1" {
		t.Fatalf("through the proxy: %d %q", resp.StatusCode, body)
	}

	// A Dockerfile's ADD http://…: a plain GET, sent on as the website's own
	// request, with none of the proxy's headers.
	pc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: tr.Proxy, DisableKeepAlives: true}}
	preq, _ := http.NewRequest("GET", "http://example.com/files/a.tar.gz?v=1", nil)
	preq.Header.Set("Proxy-Authorization", "Basic c2VjcmV0")
	resp, err = pc.Do(preq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != `file example.com /files/a.tar.gz?v=1 close proxy-auth=""` {
		t.Fatalf("a plain GET through the proxy: %d %q", resp.StatusCode, body)
	}

	// What the proxy refuses, and how.
	ask := func(req string) (int, string) {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", ln.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		io.WriteString(conn, req)
		r, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%q: %v", req, err)
		}
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	for _, c := range []struct {
		req, says string
		code      int
	}{
		{"CONNECT private.org:443 HTTP/1.1\r\nHost: private.org:443\r\n\r\n", "only private addresses", 403},
		{"CONNECT 10.0.0.5:443 HTTP/1.1\r\nHost: 10.0.0.5:443\r\n\r\n", "by name, not by address", 403},
		{"CONNECT " + testPublic4 + ":443 HTTP/1.1\r\nHost: " + testPublic4 + ":443\r\n\r\n", "by name, not by address", 403},
		{"CONNECT localhost:443 HTTP/1.1\r\nHost: localhost:443\r\n\r\n", "by name, not by address", 403},
		{"CONNECT example.com:5000 HTTP/1.1\r\nHost: example.com:5000\r\n\r\n", "only to port 443", 403},
		{"CONNECT example.com:80 HTTP/1.1\r\nHost: example.com:80\r\n\r\n", "only to port 443", 403},
		{"POST http://example.com/ HTTP/1.1\r\nHost: example.com\r\nContent-Length: 0\r\n\r\n", "CONNECT name:443, or GET http://name/", 405},
		{"GET https://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n", "CONNECT name:443, or GET http://name/", 405},
		{"GET http://example.com:8080/ HTTP/1.1\r\nHost: example.com:8080\r\n\r\n", "only to port 443 (HTTPS) or 80", 403},
		{"GET http://192.168.1.1/admin HTTP/1.1\r\nHost: 192.168.1.1\r\n\r\n", "by name, not by address", 403},
		{"GET http://private.org/ HTTP/1.1\r\nHost: private.org\r\n\r\n", "only private addresses", 403},
		{"CONNECT nowhere.example:443 HTTP/1.1\r\nHost: nowhere.example:443\r\n\r\n", "could not be reached", 502},
	} {
		code, says := ask(c.req)
		if code != c.code || !strings.Contains(says, c.says) {
			t.Errorf("%q: %d %q, want %d %q", strings.SplitN(c.req, "\r\n", 2)[0], code, says, c.code, c.says)
		}
	}
	for _, d := range f.dials() {
		if !strings.HasPrefix(d, testPublic4+":") && !strings.HasPrefix(d, "["+testPublic6+"]:") {
			t.Fatalf("the proxy dialed %s", d)
		}
	}
	b := &buildNet{filter: f.n}
	got := b.turnedAway()
	if !slices.Contains(got, "private.org") || !slices.Contains(got, "example.com:5000") || !slices.Contains(got, "10.0.0.5:443") {
		t.Fatalf("turned away: %v", got)
	}
	err = buildNetErr(errors.New("pulling 10.0.0.5:5000/x:1: failed"), b)
	if !strings.Contains(err.Error(), "its filter turned away: ") || !strings.Contains(err.Error(), "private.org") {
		t.Fatalf("the error: %v", err)
	}
	if err := buildNetErr(nil, b); err != nil {
		t.Fatalf("no failure: %v", err)
	}
}

// A build's containers join its namespace, with the filter as their name
// server and no proxy variables; Podman gets the proxy instead of any other.
func TestBuildNetArgsAndEnv(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://corp-proxy:3128")
	t.Setenv("no_proxy", "10.0.0.0/8")
	b := &buildNet{ns: "cclab-b0123", proxy: "http://10.66.0.1:3128"}
	if got := strings.Join(b.runArgs(), " "); got != "--network ns:/run/netns/cclab-b0123 --dns 10.66.0.1 --http-proxy=false" {
		t.Fatalf("run args: %s", got)
	}
	env := b.environ()
	for _, kv := range env {
		if strings.Contains(kv, "corp-proxy") || strings.HasPrefix(strings.ToUpper(kv), "NO_PROXY=") {
			t.Fatalf("the machine's proxy kept: %s", kv)
		}
	}
	for _, want := range []string{"HTTPS_PROXY=http://10.66.0.1:3128", "https_proxy=http://10.66.0.1:3128", "HTTP_PROXY=http://10.66.0.1:3128"} {
		if !slices.Contains(env, want) {
			t.Fatalf("no %s in %v", want, env)
		}
	}
	if a, b := buildNetNS("fyp-labbake-1"), buildNetNS("fyp-labbake-2"); a == b || !strings.HasPrefix(a, "cclab-b") {
		t.Fatalf("namespaces: %s %s", a, b)
	}
}
