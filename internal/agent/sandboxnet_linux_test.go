//go:build linux

package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// TestSandboxNetInANamespace runs the filter as a sandbox meets it: in a
// network namespace made as a sandbox's is (makeSandboxNetNS), with its
// sockets made there (listenSandboxNet). A program in the namespace finds a
// website on its list by name and reaches it through the filter; it has no
// way out but the filter. It needs root and ip; it touches nothing outside
// its own namespace (not named cclab-, which agents clean up).
func TestSandboxNetInANamespace(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("needs ip")
	}
	ns := "cctest-sb-" + strconv.Itoa(os.Getpid())
	if err := makeSandboxNetNS(ns, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeNetNS(ns) })
	route := func() []string {
		out, err := exec.Command("ip", "-n", ns, "-4", "route").CombinedOutput()
		if err != nil {
			t.Fatalf("ip route: %v %s", err, out)
		}
		return strings.Fields(strings.TrimSpace(string(out)))
	}
	if r := route(); len(r) != 0 {
		t.Fatalf("a sandbox's namespace without the internet has a route: %q", r)
	}
	if link, err := exec.Command("ip", "-n", ns, "-d", "-o", "link", "show", sandboxTAP).CombinedOutput(); err != nil ||
		!strings.Contains(string(link), "tun type tap") || !strings.Contains(string(link), "state UP") && !strings.Contains(string(link), "NO-CARRIER") {
		t.Fatalf("the namespace's TAP: %v %s", err, link)
	}

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello from %s", r.Host)
	}))
	defer site.Close()
	l80, l443, l53, u53, err := listenSandboxNet(ns)
	if err != nil {
		t.Fatal(err)
	}
	n := newSandboxNet("sbx_nstest", netip.MustParseAddr(sandboxHostIP), []string{"pypi.org"}, nil)
	n.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr(testPublic4)}, nil
	}
	n.dial = func(ctx context.Context, addr string) (net.Conn, error) {
		var d net.Dialer // from the machine's namespace, as the real one
		return d.DialContext(ctx, "tcp", site.Listener.Addr().String())
	}
	n.serve(l80, l443, l53, u53)
	t.Cleanup(n.close)

	// One route now: the filter's network, on the TAP. No way out.
	if r := route(); len(r) < 3 || r[0] != "10.66.0.0/24" || r[2] != sandboxTAP || slices.Contains(r, "default") {
		t.Fatalf("the namespace's routes: %q", r)
	}

	// A program in the namespace, as in a sandbox.
	var dns, web net.Conn
	var outErr error
	if err := inNetns("/run/netns/"+ns, func() error {
		var err error
		if dns, err = net.Dial("udp4", sandboxHostIP+":53"); err != nil {
			return err
		}
		if web, err = net.DialTimeout("tcp4", sandboxHostIP+":80", 5*time.Second); err != nil {
			return err
		}
		_, outErr = net.DialTimeout("tcp4", "1.1.1.1:443", 2*time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	defer web.Close()
	if outErr == nil || !strings.Contains(outErr.Error(), "unreachable") {
		t.Fatalf("a website dialed by address from the namespace: %v", outErr)
	}

	dns.SetDeadline(time.Now().Add(5 * time.Second))
	dns.Write(dnsQuery(t, 5, "pypi.org.", dnsmessage.TypeA))
	buf := make([]byte, 1500)
	nr, err := dns.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if r := readDNS(t, buf[:nr]); !slices.Equal(r.a, []string{sandboxHostIP}) {
		t.Fatalf("pypi.org from the namespace: %+v", r)
	}

	web.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(web, "GET / HTTP/1.1\r\nHost: pypi.org\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(web), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "hello from pypi.org" {
		t.Fatalf("pypi.org from the namespace: %d %q", resp.StatusCode, body)
	}
}
