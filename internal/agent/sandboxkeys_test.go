package agent

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

const testPlaceholder = "meshly-secret-0123456789abcdef0123456789abcdef"

// testKey has characters a query or a path must escape.
var testKey = proto.LabSecret{Name: "OPENAI_API_KEY", Placeholder: testPlaceholder, Value: "sk-real+key/=42", Hosts: []string{"example.com"}}

func TestSandboxCAIsMadeOnceAndKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "labs")
	ca, err := loadSandboxCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, err := loadSandboxCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ca.pem != again.pem || !strings.HasPrefix(ca.pem, "-----BEGIN CERTIFICATE-----") || !ca.cert.IsCA {
		t.Fatalf("the authority changed, or isn't one:\n%s\n%s", ca.pem, again.pem)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(filepath.Join(dir, "sandbox-ca.key")); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("the authority's key: %v %v", st.Mode(), err)
		}
	}
	leaf, err := again.leaf("api.openai.com")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(ca.pem))
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{DNSName: "api.openai.com", Roots: roots}); err != nil {
		t.Errorf("a host's certificate doesn't check out against the authority: %v", err)
	}
	if same, _ := again.leaf("api.openai.com"); same != leaf {
		t.Error("a host's certificate was made again")
	}
	// Half of it gone: refused, not made again over the other half.
	os.Remove(filepath.Join(dir, "sandbox-ca.crt"))
	if _, err := loadSandboxCA(dir); err == nil {
		t.Error("an authority without its certificate was taken")
	}
}

// keySite is the website a key is for: it says what each request brought.
type seen struct {
	Auth, APIKey, Query, Path, Host, Proto, Basic string
}

func keySite(t *testing.T) *httptest.Server {
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pass, _ := r.BasicAuth()
		if r.URL.Path == "/stream" {
			w.Write([]byte("one\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done() // the rest never comes: the first line must arrive on its own
			return
		}
		if r.URL.Path == "/ws" { // a WebSocket's upgrade: then each line comes back
			c, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			// Whether the key came, not the key: answers' headers hide it.
			fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Got-Key: %t\r\n\r\n",
				r.Header.Get("Authorization") == "Bearer "+testKey.Value)
			rw.Flush()
			for {
				line, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				rw.WriteString("echo " + line)
				rw.Flush()
			}
		}
		w.Header().Set("X-Echo", r.Header.Get("Authorization"))
		json.NewEncoder(w).Encode(seen{r.Header.Get("Authorization"), r.Header.Get("X-Api-Key"), r.URL.Query().Get("key"),
			r.URL.Path, r.Host, r.Proto, pass})
	}))
	site.EnableHTTP2 = true
	site.StartTLS()
	t.Cleanup(site.Close)
	return site
}

func keyNet(t *testing.T, site *httptest.Server) (*fakeNet, *sandboxCA) {
	t.Helper()
	ca, err := loadSandboxCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	up := x509.NewCertPool()
	up.AddCert(site.Certificate())
	f := newFakeNet(t, []string{"example.com", "www.example.com"}, func(n *sandboxNet) {
		n.ca, n.secrets, n.upRoots = ca, []proto.LabSecret{testKey}, up
	})
	f.site(443, site.Listener.Addr().String())
	return f, ca
}

func trusting(ca *sandboxCA) *tls.Config {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(ca.pem))
	return &tls.Config{RootCAs: roots}
}

func getSeen(t *testing.T, c *http.Client, req *http.Request) (seen, *http.Response) {
	t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var s seen
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s: %d %s", req.URL, resp.StatusCode, b)
	}
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	return s, resp
}

func TestSandboxKeysAreAddedOnTheWayOut(t *testing.T) {
	site := keySite(t)
	f, ca := keyNet(t, site)
	c := f.client(trusting(ca))

	req, _ := http.NewRequest("GET", "https://example.com/bot"+testPlaceholder+"/send?key="+testPlaceholder+"&n=1", nil)
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	req.Header.Set("X-Api-Key", testPlaceholder)
	got, resp := getSeen(t, c, req)
	want := seen{Auth: "Bearer " + testKey.Value, APIKey: testKey.Value, Query: testKey.Value, Path: "/bot" + testKey.Value + "/send",
		Host: "example.com", Proto: "HTTP/2.0"}
	if got != want {
		t.Errorf("the website saw\n%+v\nwant\n%+v", got, want)
	}
	if echo := resp.Header.Get("X-Echo"); echo != "Bearer "+testPlaceholder {
		t.Errorf("the key came back to the sandbox in a header: %q", echo)
	}
	if issuer := resp.TLS.PeerCertificates[0].Issuer.CommonName; issuer != ca.cert.Subject.CommonName {
		t.Errorf("the sandbox's TLS was signed by %q, not the machine's authority", issuer)
	}

	// A Basic login's password (git with a token, say).
	req, _ = http.NewRequest("GET", "https://example.com/repo.git/info/refs", nil)
	req.SetBasicAuth("x-access-token", testPlaceholder)
	if got, _ := getSeen(t, c, req); got.Basic != testKey.Value {
		t.Errorf("the Basic login's password: %q", got.Basic)
	}

	// HTTP/2 both ways.
	h2 := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", f.https)
		},
		TLSClientConfig:   trusting(ca),
		ForceAttemptHTTP2: true,
	}}
	req, _ = http.NewRequest("POST", "https://example.com/v1/chat", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	got, resp = getSeen(t, h2, req)
	if resp.Proto != "HTTP/2.0" || got.Proto != "HTTP/2.0" || got.Auth != "Bearer "+testKey.Value {
		t.Errorf("over HTTP/2: the sandbox spoke %s, the website heard %s with %q", resp.Proto, got.Proto, got.Auth)
	}

	// A new value counts from the next request.
	f.n.setSecrets([]proto.LabSecret{{Name: testKey.Name, Placeholder: testPlaceholder, Value: "sk-new-value-77", Hosts: testKey.Hosts}})
	req, _ = http.NewRequest("GET", "https://example.com/", nil)
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	if got, _ := getSeen(t, c, req); got.Auth != "Bearer sk-new-value-77" {
		t.Errorf("after a new value: %q", got.Auth)
	}
}

func TestSandboxKeysGoOnlyToTheirHosts(t *testing.T) {
	site := keySite(t)
	f, ca := keyNet(t, site)

	// Another name on the list, with no key: joined byte for byte, as ever.
	// The program sees the website's own certificate, and the placeholder
	// arrives as it was.
	direct := f.client(site.Client().Transport.(*http.Transport).TLSClientConfig.Clone())
	req, _ := http.NewRequest("GET", "https://www.example.com/", nil)
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	if got, _ := getSeen(t, direct, req); got.Auth != "Bearer "+testPlaceholder {
		t.Errorf("a key went to a host it isn't for: %q", got.Auth)
	}

	// The key's host with another Host header: refused, not carried there.
	c := f.client(trusting(ca))
	req, _ = http.NewRequest("GET", "https://example.com/", nil)
	req.Host = "evil.com"
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("a Host that isn't the TLS's name: %d", resp.StatusCode)
	}

	// Plain HTTP: never a key.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Header.Get("Authorization"))
	}))
	defer plain.Close()
	f.site(80, plain.Listener.Addr().String())
	req, _ = http.NewRequest("GET", "http://example.com/", nil)
	req.Header.Set("Authorization", "Bearer "+testPlaceholder)
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "Bearer "+testPlaceholder {
		t.Errorf("over plain HTTP the website saw %q", b)
	}
}

func TestSandboxKeysStreamAnswers(t *testing.T) {
	site := keySite(t)
	f, ca := keyNet(t, site)
	c := f.client(trusting(ca))
	resp, err := c.Get("https://example.com/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "one\n" {
		t.Fatalf("the first line of a streamed answer: %q, %v", line, err)
	}
}

// A WebSocket to a key's website: the upgrade gets the key, then the bytes
// flow both ways until either side closes.
func TestSandboxKeysCarryWebSockets(t *testing.T) {
	site := keySite(t)
	f, ca := keyNet(t, site)
	conf := trusting(ca)
	conf.ServerName, conf.NextProtos = "example.com", []string{"http/1.1"}
	raw, err := net.Dial("tcp4", f.https)
	if err != nil {
		t.Fatal(err)
	}
	c := tls.Client(raw, conf)
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
		"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nAuthorization: Bearer %s\r\n\r\n", testPlaceholder)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the upgrade: %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Got-Key") != "true" {
		t.Error("the website's upgrade came without the key")
	}
	for _, msg := range []string{"hello\n", "again\n"} {
		io.WriteString(c, msg)
		if line, err := br.ReadString('\n'); err != nil || line != "echo "+msg {
			t.Fatalf("over the WebSocket: %q, %v", line, err)
		}
	}
}

func TestAddKeys(t *testing.T) {
	other := proto.LabSecret{Name: "B", Placeholder: "meshly-secret-ffff", Value: "b-value", Hosts: []string{"b.example"}}
	r, _ := http.NewRequest("GET", "https://example.com/a%2F"+testPlaceholder+"?q="+testPlaceholder, nil)
	r.Header.Set("X-One", "1 "+testPlaceholder+" 2 "+testPlaceholder)
	used := addKeys(r, []proto.LabSecret{testKey, other})
	if len(used) != 1 || used[0] != testKey.Name {
		t.Errorf("used %q", used)
	}
	if got := r.Header.Get("X-One"); got != "1 "+testKey.Value+" 2 "+testKey.Value {
		t.Errorf("a header: %q", got)
	}
	if q, _ := url.ParseQuery(r.URL.RawQuery); q.Get("q") != testKey.Value {
		t.Errorf("the query: %q", r.URL.RawQuery)
	}
	if r.URL.Path != "/a/"+testKey.Value || !strings.Contains(r.URL.EscapedPath(), "a%2F") {
		t.Errorf("the path: %q (%q)", r.URL.Path, r.URL.EscapedPath())
	}
	h := http.Header{"X-Echo": {"Bearer " + testKey.Value}}
	hideKeys(h, []proto.LabSecret{testKey})
	if h.Get("X-Echo") != "Bearer "+testPlaceholder {
		t.Errorf("hidden: %q", h.Get("X-Echo"))
	}
}

func TestInternetKeyCountsKeys(t *testing.T) {
	allow := []string{"example.com"}
	a := internetKey(allow, []proto.LabSecret{testKey}, nil)
	changed := testKey
	changed.Value = "another"
	if a == internetKey(allow, nil, nil) || a == internetKey(allow, []proto.LabSecret{changed}, nil) || a != internetKey(allow, []proto.LabSecret{testKey}, nil) {
		t.Error("a sandbox's keys don't show in its internet's key")
	}
	if internetKey(nil, []proto.LabSecret{testKey}, nil) != "" {
		t.Error("no internet, yet a key")
	}
	if strings.Contains(a, testKey.Value) {
		t.Error("the key itself is in its internet's key")
	}
	if s := (proto.LabSpec{Secrets: []proto.LabSecret{testKey}}); strings.Contains(fmt.Sprintf("%v %+v", s, s), testKey.Value) {
		t.Error("a spec printed shows its keys")
	}
}
