package agent

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// startPiko runs a Piko server (v0.10.1, the version the agent's library
// speaks) on free local ports, without token checks, for the test's length,
// and returns its proxy (visitors) and upstream (tunnels) addresses. The
// binary is found as dev-up.sh finds it: $PIKO, piko on the PATH, or the one
// packaged in dist/Meshly. The test is skipped without one: Piko's own
// in-process test server would add some 45 modules to go.mod.
func startPiko(t *testing.T) (proxy, upstream string) {
	t.Helper()
	bin := os.Getenv("PIKO")
	if bin == "" {
		bin, _ = exec.LookPath("piko")
	}
	if bin == "" {
		bin, _ = filepath.Abs("../../dist/Meshly/agent/piko")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip("no piko binary: go install github.com/andydunstall/piko@v0.10.1, or set PIKO")
	}
	free := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	proxy, upstream = free(), free()
	cmd := exec.Command(bin, "server", "--proxy.bind-addr", proxy, "--upstream.bind-addr", upstream,
		"--admin.bind-addr", free(), "--cluster.gossip.bind-addr", free())
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	eventually(t, "Piko listens", func() bool {
		c, err := net.Dial("tcp", upstream)
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	return proxy, upstream
}

// eventually waits up to 10 s for ok.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A renewal against a real Piko server loses no request. While both tunnels
// are connected, both serve (Piko sends requests to them in turn); a request in
// flight on the old one finishes before it is shut; and once it is shut, Piko
// sends it nothing more. With Piko's own forwarder, the old connection was
// only told to stop taking streams and stayed on Piko's list, so the next
// request sent its way failed with a 502 ("gone").
func TestTunnelRenewalLosesNoRequest(t *testing.T) {
	r := newTunnelRig(t)
	ts := &Tunnels{URL: "http://" + r.upstream}
	defer ts.StopAll()
	now := time.Now()
	ts.Sync(r.want, "first", now.Add(time.Minute).Unix()) // near its end: the next Sync renews it
	eventually(t, "the first tunnel serves", func() bool { return r.get("/") == 200 })
	first := ts.m["shop"]

	slow := make(chan int, 1)
	go func() { slow <- r.get("/slow") }()
	eventually(t, "the slow request is on the first tunnel", func() bool { return first.active.Load() == 1 })

	ts.Sync(r.want, "second", now.Add(10*time.Minute).Unix())
	second := ts.m["shop"]
	if second == first {
		t.Fatal("the tunnel was not renewed")
	}
	eventually(t, "the second tunnel connects", func() bool { return second.up.Load() })
	for i := range 6 {
		if code := r.get("/"); code != 200 {
			t.Fatalf("request %d with both tunnels up: %d", i, code)
		}
	}
	if !first.alive() {
		t.Fatal("the old tunnel was shut with a request in flight")
	}

	r.release <- struct{}{}
	if code := <-slow; code != 200 {
		t.Fatalf("the request in flight on the old tunnel: %d", code)
	}
	eventually(t, "the old tunnel is shut once idle", func() bool { return !first.alive() })
	for i := range 6 {
		if code := r.get("/"); code != 200 {
			t.Fatalf("request %d after the renewal: %d", i, code)
		}
	}
}

// An app no longer wanted here (moved, or replaced by a redeploy) keeps its
// tunnel a moment: a request in flight finishes, and only then is the tunnel
// shut, before the reconciler removes the container. Piko then has nowhere
// to send the app's requests from this machine.
func TestTunnelOfAppGoneDrainsFirst(t *testing.T) {
	r := newTunnelRig(t)
	ts := &Tunnels{URL: "http://" + r.upstream}
	defer ts.StopAll()
	exp := time.Now().Add(10 * time.Minute).Unix()
	ts.Sync(r.want, "t", exp)
	eventually(t, "the tunnel serves", func() bool { return r.get("/") == 200 })
	tn := ts.m["shop"]

	slow := make(chan int, 1)
	go func() { slow <- r.get("/slow") }()
	eventually(t, "the slow request is on the tunnel", func() bool { return tn.active.Load() == 1 })
	ts.Sync(map[string]int{}, "t", exp)
	time.Sleep(300 * time.Millisecond)
	if !tn.alive() {
		t.Fatal("the tunnel was shut with a request in flight")
	}
	r.release <- struct{}{}
	if code := <-slow; code != 200 {
		t.Fatalf("the request in flight: %d", code)
	}
	eventually(t, "the tunnel is shut once idle", func() bool { return !tn.alive() })
	if code := r.get("/"); code == 200 {
		t.Fatal("the app is still served from here after it left")
	}
}

// tunnelRig is a Piko server and an app (endpoint "shop") whose /slow
// requests wait for release: a long upload or download.
type tunnelRig struct {
	proxy, upstream string
	want            map[string]int // the agent's view: shop -> the app's port
	release         chan struct{}
	visitor         *http.Client
}

func newTunnelRig(t *testing.T) *tunnelRig {
	t.Helper()
	r := &tunnelRig{release: make(chan struct{})}
	r.proxy, r.upstream = startPiko(t)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/slow" {
			<-r.release
		}
		io.WriteString(w, "ok")
	}))
	t.Cleanup(func() {
		close(r.release) // first, so a request still waiting lets the app close
		app.Close()
	})
	r.want = map[string]int{"shop": app.Listener.Addr().(*net.TCPAddr).Port}
	// Each request on a new connection, so Piko picks an upstream for each.
	r.visitor = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 15 * time.Second}
	return r
}

// get sends a visitor's request for the app through Piko: its status, or 0 if
// none came back.
func (r *tunnelRig) get(path string) int {
	req, _ := http.NewRequest("GET", "http://"+r.proxy+path, nil)
	req.Header.Set("x-piko-endpoint", "shop")
	resp, err := r.visitor.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// A Piko token's expiry is in Unix seconds. A fresh one every sync must not
// swap the tunnel until the current token is near its end.
func TestTunnelRenewsOnlyNearTheTokensEnd(t *testing.T) {
	now := time.Now()
	in := func(d time.Duration) int64 { return now.Add(d).Unix() }
	if renewDue(in(10*time.Minute), in(10*time.Minute)+10, now) {
		t.Fatal("a token with 10 minutes left was renewed")
	}
	if !renewDue(in(3*time.Minute), in(10*time.Minute), now) {
		t.Fatal("a token with 3 minutes left was not renewed")
	}
	if renewDue(in(3*time.Minute), in(3*time.Minute), now) {
		t.Fatal("renewed with no later token")
	}
}
