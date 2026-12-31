package agent

// A sandbox's API keys (decision 0063): the filter adds them on the way out.
//
// The control plane keeps each key, encrypted, with the websites it is for
// (its hosts). A sandbox started with keys gets, in its spec, each key's
// value and a placeholder made for that sandbox alone; its programs see only
// the placeholder, in the key's variable (labguest/sandbox_env.go), and its
// internet list has the keys' hosts.
//
// A call to one of those hosts on port 443 is not joined byte for byte as
// other websites are (sandboxnet.go): the filter answers its TLS itself with
// a certificate for the host signed by this machine's certificate authority
// (sandboxCA), which the sandbox trusts (its init put it in its trust store),
// reads each HTTP request, puts the key in place of its placeholder in the
// request's headers (a Basic login's password too), its path and its query,
// and sends it on to the host over TLS of its own, checked against the
// machine's trusted authorities: HTTP/1.1, HTTP/2 and WebSockets. Answers come
// back as they are, with the key hidden again in their headers.
//
//   - A key goes only to its own hosts: a placeholder sent anywhere else
//     stays a placeholder. The request goes to the host its TLS asked for,
//     whatever its Host header says (a CDN shared by many sites can't be
//     made to carry it to another).
//   - Never over plain HTTP: a call on port 80 carries the placeholder.
//   - A website that writes the key back in its answer's body shows it to
//     the sandbox: the filter hides it in headers only.
//   - The certificate authority's key is this machine's alone, in its labs
//     folder (0600), made once; only this machine's sandboxes trust it.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

const (
	sandboxCAYears   = 10
	sandboxLeafLife  = 7 * 24 * time.Hour
	sandboxLeafCache = 1024 // certificates kept, one a host
	sandboxKeyHide   = 8    // a key shorter than this is not hidden in answers: it could be anything
)

// sandboxCA is this machine's certificate authority for sandboxes' keys.
type sandboxCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string // the certificate, as a sandbox's init carries it

	leafKey *ecdsa.PrivateKey // every host's certificate's key: they live in memory only
	mu      sync.Mutex
	leaves  map[string]*tls.Certificate
}

// loadSandboxCA reads the authority in dir, or makes it there the first time.
func loadSandboxCA(dir string) (*sandboxCA, error) {
	certPath, keyPath := filepath.Join(dir, "sandbox-ca.crt"), filepath.Join(dir, "sandbox-ca.key")
	ca := &sandboxCA{leaves: map[string]*tls.Certificate{}}
	cb, cerr := os.ReadFile(certPath)
	kb, kerr := os.ReadFile(keyPath)
	switch {
	case cerr == nil && kerr == nil:
		if err := ca.parse(cb, kb); err != nil {
			return nil, fmt.Errorf("the sandboxes' certificate authority in %s: %w", dir, err)
		}
	case errors.Is(cerr, os.ErrNotExist) && errors.Is(kerr, os.ErrNotExist):
		var err error
		if cb, kb, err = makeSandboxCA(); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		// The key first: a certificate without its key is never left behind.
		if err := writeFileSync(keyPath, kb, 0o600); err != nil {
			return nil, err
		}
		if err := writeFileSync(certPath, cb, 0o644); err != nil {
			return nil, err
		}
		if err := ca.parse(cb, kb); err != nil {
			return nil, err
		}
		log.Printf("labs: made this machine's certificate authority for sandboxes' API keys (%s)", certPath)
	default:
		return nil, fmt.Errorf("the sandboxes' certificate authority in %s: one of its two files is missing or unreadable", dir)
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	ca.leafKey = k
	return ca, nil
}

func makeSandboxCA() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	host, _ := os.Hostname()
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{Organization: []string{"Meshly"}, CommonName: "Meshly sandbox keys (" + host + ")"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(sandboxCAYears, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), nil
}

func (ca *sandboxCA) parse(certPEM, keyPEM []byte) error {
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyPEM)
	if cb == nil || kb == nil {
		return errors.New("not PEM")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return err
	}
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return err
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || !key.PublicKey.Equal(cert.PublicKey) {
		return errors.New("its key is not its certificate's")
	}
	if !cert.IsCA || time.Now().After(cert.NotAfter) {
		return errors.New("its certificate is no authority, or it has run out")
	}
	ca.cert, ca.key, ca.pem = cert, key, string(pem.EncodeToMemory(cb))
	return nil
}

func randomSerial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n.Add(n, big.NewInt(1))
}

// leaf is a certificate for host, signed by the authority, made once a week.
func (ca *sandboxCA) leaf(host string) (*tls.Certificate, error) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if c := ca.leaves[host]; c != nil && time.Until(c.Leaf.NotAfter) > 24*time.Hour {
		return c, nil
	}
	now := time.Now()
	until := now.Add(sandboxLeafLife)
	if until.After(ca.cert.NotAfter) {
		until = ca.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     until,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &ca.leafKey.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	if len(ca.leaves) >= sandboxLeafCache {
		ca.leaves = map[string]*tls.Certificate{}
	}
	c := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: ca.leafKey, Leaf: leaf}
	ca.leaves[host] = c
	return c, nil
}

// writeFileSync writes a new file whole and flushes it.
func writeFileSync(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// --- the machine's authority, once

// sandboxCA is this machine's authority for sandboxes' keys, read or made
// the first time it is asked for; nil when it can't be.
func (m *labManager) sandboxCA() *sandboxCA {
	if m == nil {
		return nil
	}
	m.caOnce.Do(func() {
		ca, err := loadSandboxCA(m.dir)
		if err != nil {
			log.Printf("labs: no API keys for sandboxes here: %v", err)
			return
		}
		m.ca = ca
	})
	return m.ca
}

// canSandboxSecrets reports whether this machine can add sandboxes' API keys
// (decision 0063): it can give them the internet, its guest agent takes a CA
// and variables in its init, and it has its certificate authority.
func (m *labManager) canSandboxSecrets() bool {
	return m.canSandboxNet() && m.sandboxEnvOK && m.sandboxCA() != nil
}

// sandboxKeys is what a starting sandbox's init carries for its keys: their
// placeholders in their variables, and the authority; none without keys.
func (m *labManager) sandboxKeys(s *labSession) (map[string]string, string) {
	m.mu.Lock()
	secrets := s.spec.Secrets
	m.mu.Unlock()
	if len(secrets) == 0 || !m.canSandboxSecrets() {
		return nil, ""
	}
	env := make(map[string]string, len(secrets))
	for _, k := range secrets {
		env[k.Name] = k.Placeholder
	}
	return env, m.sandboxCA().pem
}

// secretsFor is a sandbox's keys, if this machine can add them.
func (m *labManager) secretsFor(spec proto.LabSpec) []proto.LabSecret {
	if !spec.Sandbox || len(spec.Secrets) == 0 || !m.canSandboxSecrets() {
		return nil
	}
	return spec.Secrets
}

// --- in the filter

// setSecrets changes the keys a sandbox's filter adds (a key's new value
// counts from the next request).
func (n *sandboxNet) setSecrets(secrets []proto.LabSecret) {
	n.mu.Lock()
	n.secrets = secrets
	n.mu.Unlock()
}

// keysFor is the keys whose hosts take host.
func (n *sandboxNet) keysFor(host string) []proto.LabSecret {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []proto.LabSecret
	for _, k := range n.secrets {
		if proto.InternetAllows(k.Hosts, host) {
			out = append(out, k)
		}
	}
	return out
}

// addKeysOn serves a sandbox's connection to host on port 443, whose client
// hello is first, as the website itself: it reads the sandbox's requests and
// sends each on to host with its keys added, until the connection ends.
func (n *sandboxNet) addKeysOn(c net.Conn, first []byte, host string) {
	if n.ca == nil {
		return
	}
	cert, err := n.ca.leaf(host)
	if err != nil {
		log.Printf("labs: sandbox %s: a certificate for %s: %v", n.id, host, err)
		return
	}
	tc := tls.Server(&replayConn{Conn: meteredConn{c, n}, first: first}, &tls.Config{
		Certificates: []tls.Certificate{*cert},
		NextProtos:   []string{"h2", "http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			up, err := n.dialHost(ctx, host, 443)
			if err != nil {
				return nil, err
			}
			if !n.track(up, false) {
				up.Close()
				return nil, net.ErrClosed
			}
			return &untrackConn{Conn: up, n: n}, nil
		},
		TLSClientConfig:     &tls.Config{ServerName: host, RootCAs: n.upRoots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: sandboxNetDialWait,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     time.Minute,
	}
	defer tr.CloseIdleConnections()

	done := make(chan struct{})
	var once sync.Once
	end := func() { once.Do(func() { close(done) }) }
	var hijacked atomic.Bool
	keys := func() []proto.LabSecret { return n.keysFor(host) }
	proxy := n.keyProxy(host, keys, tr)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
			if hijacked.Load() { // a WebSocket that has ended
				end()
			}
		}),
		ReadHeaderTimeout: sandboxNetHelloWait,
		IdleTimeout:       sandboxNetIdle,
		ErrorLog:          log.New(io.Discard, "", 0),
		ConnState: func(_ net.Conn, st http.ConnState) {
			switch st {
			case http.StateClosed:
				end()
			case http.StateHijacked:
				hijacked.Store(true)
			}
		},
	}
	go srv.Serve(&oneConnListener{c: tc, done: done, end: end})
	select {
	case <-done:
	case <-n.done:
	}
	srv.Close()
	tc.Close()
}

// keyProxy sends a sandbox's requests on to host, with keys added.
func (n *sandboxNet) keyProxy(host string, keys func() []proto.LabSecret, tr http.RoundTripper) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "https", host, host
			for _, name := range addKeys(pr.Out, keys()) {
				n.keyUsed(name, host)
			}
		},
		Transport:     tr,
		FlushInterval: -1, // a model's answer streams as it comes
		ModifyResponse: func(res *http.Response) error {
			hideKeys(res.Header, keys())
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "this sandbox's internet filter could not reach "+host+": "+err.Error(), http.StatusBadGateway)
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			r.Host = h
		}
		if !strings.EqualFold(strings.TrimSuffix(r.Host, "."), host) {
			http.Error(w, "this connection is to "+host+", not "+r.Host, http.StatusMisdirectedRequest)
			return
		}
		rp.ServeHTTP(w, r)
	})
}

// keyUsed logs, once a sandbox, that a key was added to a call to host.
func (n *sandboxNet) keyUsed(name, host string) {
	n.mu.Lock()
	first := !n.keysLogged[name+" "+host] && len(n.keysLogged) < 1000
	if first {
		if n.keysLogged == nil {
			n.keysLogged = map[string]bool{}
		}
		n.keysLogged[name+" "+host] = true
	}
	n.mu.Unlock()
	if first {
		log.Printf("labs: sandbox %s: added its key %s to a call to %s", n.id, name, host)
	}
}

// addKeys puts each key in place of its placeholder in r's headers (a Basic
// login's password too), path and query, and returns the keys it added.
func addKeys(r *http.Request, keys []proto.LabSecret) []string {
	used := map[string]bool{}
	swap := func(s string, escape func(string) string) string {
		for _, k := range keys {
			if k.Placeholder != "" && strings.Contains(s, k.Placeholder) {
				s = strings.ReplaceAll(s, k.Placeholder, escape(k.Value))
				used[k.Name] = true
			}
		}
		return s
	}
	same := func(s string) string { return s }
	for name, vals := range r.Header {
		for i, v := range vals {
			if (name == "Authorization" || name == "Proxy-Authorization") && len(v) > 6 && strings.EqualFold(v[:6], "basic ") {
				if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v[6:])); err == nil {
					if s, t := string(raw), swap(string(raw), same); t != s {
						v = v[:6] + base64.StdEncoding.EncodeToString([]byte(t))
					}
				}
			}
			vals[i] = swap(v, same)
		}
	}
	if r.URL.RawQuery != "" {
		r.URL.RawQuery = swap(r.URL.RawQuery, url.QueryEscape)
	}
	if r.URL.RawPath != "" {
		r.URL.RawPath = swap(r.URL.RawPath, url.PathEscape)
	}
	r.URL.Path = swap(r.URL.Path, same)
	out := make([]string, 0, len(used))
	for name := range used {
		out = append(out, name)
	}
	return out
}

// hideKeys puts each key's placeholder back in place of the key in an
// answer's headers.
func hideKeys(h http.Header, keys []proto.LabSecret) {
	for _, vals := range h {
		for i, v := range vals {
			for _, k := range keys {
				if len(k.Value) >= sandboxKeyHide && strings.Contains(v, k.Value) {
					v = strings.ReplaceAll(v, k.Value, k.Placeholder)
				}
			}
			vals[i] = v
		}
	}
}

// --- connections

// replayConn reads first, then the connection: the client hello the filter
// read to learn the host, which the TLS server needs too.
type replayConn struct {
	net.Conn
	first []byte
}

func (r *replayConn) Read(p []byte) (int, error) {
	if len(r.first) > 0 {
		k := copy(p, r.first)
		r.first = r.first[k:]
		return k, nil
	}
	return r.Conn.Read(p)
}

// meteredConn counts a sandbox's side of a connection against its limits,
// as splice does: its bytes in all, and its bytes a second.
type meteredConn struct {
	net.Conn
	n *sandboxNet
}

func (m meteredConn) Read(p []byte) (int, error) {
	k, err := m.Conn.Read(p)
	if k > 0 && !m.n.spend(k) {
		m.Conn.Close()
		return k, net.ErrClosed
	}
	return k, err
}

func (m meteredConn) Write(p []byte) (int, error) {
	if !m.n.spend(len(p)) {
		m.Conn.Close()
		return 0, net.ErrClosed
	}
	return m.Conn.Write(p)
}

// spend counts k bytes, and waits while the sandbox is over its rate; false:
// it has used all it may, or its filter closed.
func (n *sandboxNet) spend(k int) bool {
	if n.used.Add(int64(k)) > n.limits.maxBytes {
		return false
	}
	if d := n.bytes.debt(k); d > 0 {
		select {
		case <-time.After(d):
		case <-n.done:
			return false
		}
	}
	return true
}

// untrackConn is a connection from the filter to a website, forgotten when
// it closes.
type untrackConn struct {
	net.Conn
	n    *sandboxNet
	once sync.Once
}

func (u *untrackConn) Close() error {
	u.once.Do(func() { u.n.untrack(u.Conn) })
	return u.Conn.Close()
}

// oneConnListener hands an http.Server one connection, then waits until
// done: the connection ended, or the listener was closed (end).
type oneConnListener struct {
	c    net.Conn
	done chan struct{}
	end  func()
	took atomic.Bool
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	if l.took.CompareAndSwap(false, true) {
		return l.c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error   { l.end(); return nil }
func (l *oneConnListener) Addr() net.Addr { return l.c.LocalAddr() }
