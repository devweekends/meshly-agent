package agent

// A sandbox's fixed outgoing address (decision 0064): its filter makes none
// of its connections from this machine. It asks its gateway for each one,
// over TLS to the gateway's proxy (gateway/proxy.go), whose certificate it
// checks by its key's hash, the pin the control plane sent: "CONNECT
// example.com:443" with the sandbox's token. The gateway looks the name up,
// connects from its own address and carries the bytes; websites see the
// gateway's address wherever the sandbox runs, never this machine's.
//
// It fails closed: with the gateway out of reach, or not ready yet (its
// spec's Gateway empty), the sandbox's connections fail. They never go out
// from here instead.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// errNoWayOut: the sandbox's internet goes through a gateway that isn't
// ready yet.
var errNoWayOut = errors.New("its gateway isn't ready yet")

// gatewayEgress is how a sandbox's filter reaches the internet through its
// gateway.
type gatewayEgress struct {
	spec proto.LabEgress
	conf *tls.Config
	dial func(ctx context.Context, addr string) (net.Conn, error) // to the gateway
}

func newGatewayEgress(spec proto.LabEgress) *gatewayEgress {
	pin := spec.Pin
	d := net.Dialer{Timeout: sandboxNetDialWait, KeepAlive: 30 * time.Second}
	return &gatewayEgress{spec: spec,
		conf: &tls.Config{
			// The gateway's certificate is its own: its key's hash is checked
			// (VerifyConnection), not a certificate authority's signature.
			InsecureSkipVerify: true,
			ServerName:         "meshly-gateway",
			MinVersion:         tls.VersionTLS13,
			NextProtos:         []string{"http/1.1"},
			ClientSessionCache: tls.NewLRUClientSessionCache(16),
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 || pin == "" || certPin(cs.PeerCertificates[0].RawSubjectPublicKeyInfo) != pin {
					return errors.New("the gateway's certificate isn't the one the control plane named")
				}
				return nil
			},
		},
		dial: func(ctx context.Context, addr string) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) }}
}

// connect asks the gateway for a connection to host:port, ready for bytes.
func (g *gatewayEgress) connect(ctx context.Context, host string, port int) (net.Conn, error) {
	if g.spec.Gateway == "" {
		return nil, errNoWayOut
	}
	raw, err := g.dial(ctx, g.spec.Gateway)
	if err != nil {
		return nil, fmt.Errorf("its gateway: %w", err)
	}
	c := tls.Client(raw, g.conf)
	deadline := time.Now().Add(sandboxNetDialWait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	c.SetDeadline(deadline)
	target := net.JoinHostPort(host, strconv.Itoa(port))
	if err := c.HandshakeContext(ctx); err != nil {
		c.Close()
		return nil, fmt.Errorf("its gateway: %w", err)
	}
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Bearer %s\r\n\r\n", target, target, g.spec.Token); err != nil {
		c.Close()
		return nil, fmt.Errorf("its gateway: %w", err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("its gateway: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		c.Close()
		switch resp.Header.Get("Meshly-Reason") {
		case "private":
			return nil, errPrivateOnly
		case "no-such-host":
			return nil, errNoSuchHost
		}
		return nil, fmt.Errorf("its gateway: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	c.SetDeadline(time.Time{})
	if br.Buffered() > 0 { // the website spoke first, in the same packet
		return &bufferedConn{Conn: c, r: br}, nil
	}
	return c, nil
}

// bufferedConn reads what its reader already holds first.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite lets the website know the sandbox is done sending (splice).
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// setEgress points the filter's connections at a gateway (nil: this
// machine's own internet). Connections open stay where they are.
func (n *sandboxNet) setEgress(spec *proto.LabEgress) {
	var e *gatewayEgress
	if spec != nil {
		e = newGatewayEgress(*spec)
	}
	n.mu.Lock()
	changed := (n.egress == nil) != (e == nil) || (e != nil && n.egress.spec != e.spec)
	n.egress = e
	n.mu.Unlock()
	if changed && spec != nil {
		log.Printf("labs: sandbox %s goes out through %s", n.id, spec)
	}
}

func (n *sandboxNet) egressNow() *gatewayEgress {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.egress
}

// egressKey is what of a sandbox's egress setInternet compares.
func egressKey(e *proto.LabEgress) string {
	if e == nil {
		return ""
	}
	return "|via " + e.Gateway + " " + e.Pin + " " + certPin([]byte(e.Token))
}

// certPin is the SHA-256 of b, in base64: a certificate's public key's is
// its pin (gateway.CertPin).
func certPin(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}
