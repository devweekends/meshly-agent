package agent

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	wire "github.com/devweekends/meshly-control-plane/pkg/tunnel"
)

// A VPS's ports (decision 0036). Its owner gives a port a link, and visitors
// of the link reach that port through this agent's tunnel (TunnelPort
// streams); `ssh -L` reaches one the same way. The connection is made from
// inside the VPS's network namespace, to its own loopback: a program that
// listens on localhost only (a dev server, say) answers too, and nothing on
// the machine itself is ever reached. Which ports programs in it listen on is
// in its report, for its page.

// vpsPID is a VPS's first program and the network namespace it was in, kept
// to save a podman call per connection. It is trusted only while that
// process is still in that namespace: a PID can be reused by another process
// once the VPS stops.
type vpsPID struct {
	pid int
	ns  string // the namespace's link, net:[inode]
}

// ownNetns is the agent's own network namespace's link, read from the thread
// asking, never the process: a thread that went into a VPS's namespace
// (dialInNetns) stays there, and when that thread was the main one,
// /proc/self names the VPS's namespace from then on.
func ownNetns() string {
	link, _ := os.Readlink("/proc/thread-self/ns/net")
	return link
}

// netns is the network namespace of VPS id's running container, as a path.
// It is never the agent's own: a VPS port must never reach the machine's.
func (m *vpsManager) netns(id string) (string, error) {
	own := ownNetns()
	m.mu.Lock()
	c, ok := m.pids[id]
	m.mu.Unlock()
	if ok {
		path := fmt.Sprintf("/proc/%d/ns/net", c.pid)
		if link, err := os.Readlink(path); err == nil && link == c.ns && link != own {
			return path, nil
		}
	}
	out, err := m.run("container", "inspect", "--format", "{{.State.Pid}}", vpsContainer(id))
	pid, perr := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || perr != nil || pid <= 0 {
		return "", errors.New("it isn't running")
	}
	path := fmt.Sprintf("/proc/%d/ns/net", pid)
	link, err := os.Readlink(path)
	if err != nil {
		return "", errors.New("it isn't running")
	}
	if link == own {
		return "", errors.New("it has no network of its own")
	}
	m.mu.Lock()
	m.pids[id] = vpsPID{pid: pid, ns: link}
	m.mu.Unlock()
	return path, nil
}

// dialPort connects to port on the loopback of the namespace at ns: IPv4
// first, then IPv6 (a program may listen on ::1 alone).
func dialPort(ns string, port int, hosts ...string) (net.Conn, error) {
	if len(hosts) == 0 {
		hosts = []string{"127.0.0.1", "::1"}
	}
	var last error
	for _, h := range hosts {
		c, err := dialInNetns(ns, net.JoinHostPort(h, strconv.Itoa(port)), 5*time.Second)
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// splice copies both ways until either side ends, then closes both.
func splice(a, b io.ReadWriteCloser) {
	var once sync.Once
	end := func() { once.Do(func() { a.Close(); b.Close() }) }
	go func() { io.Copy(a, b); end() }()
	io.Copy(b, a)
	end()
}

// servePort answers a TunnelPort stream: a link's visitor, to port inside
// VPS spec.
func (a *Agent) servePort(st net.Conn, spec proto.VPSSpec, port int) {
	refuse := func(msg string) { wire.WriteLine(st, proto.TunnelReply{Error: msg}) }
	if port < 1 || port > 65535 {
		refuse("no such port")
		return
	}
	ns, err := a.vps.netns(spec.ID)
	if err != nil {
		refuse(err.Error())
		return
	}
	c, err := dialPort(ns, port)
	if err != nil {
		refuse(fmt.Sprintf("nothing answers on port %d inside %s", port, spec.Name))
		return
	}
	defer c.Close()
	wire.WriteLine(st, proto.TunnelReply{OK: true})
	splice(st, c)
}

// loopbackHost says whether an SSH client asked to forward to the VPS's own
// loopback, the only place `ssh -L` may reach from here.
func loopbackHost(h string) bool {
	if h == "localhost" || h == "ip6-localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// directTCPIP is an SSH client's request to forward a connection (RFC 4254 7.2).
type directTCPIP struct {
	Host     string
	Port     uint32
	OrigHost string
	OrigPort uint32
}

// sshForward answers `ssh -L`: a connection to a port on the VPS's own
// loopback, carried in an SSH channel.
func (a *Agent) sshForward(spec proto.VPSSpec, nc ssh.NewChannel) {
	var req directTCPIP
	if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil {
		nc.Reject(ssh.ConnectionFailed, "a forwarding request this server can't read")
		return
	}
	if !loopbackHost(req.Host) || req.Port < 1 || req.Port > 65535 {
		nc.Reject(ssh.Prohibited, "only ports on the VPS's own loopback can be forwarded (ssh -L 8080:localhost:PORT)")
		return
	}
	ns, err := a.vps.netns(spec.ID)
	if err != nil {
		nc.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	hosts := []string{"127.0.0.1", "::1"}
	if ip := net.ParseIP(req.Host); ip != nil {
		hosts = []string{ip.String()}
	}
	c, err := dialPort(ns, int(req.Port), hosts...)
	if err != nil {
		nc.Reject(ssh.ConnectionFailed, fmt.Sprintf("nothing answers on port %d inside %s", req.Port, spec.Name))
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		c.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	log.Printf("vps %s: ssh forwarding to port %d", spec.Name, req.Port)
	splice(ch, c)
}

// listenings are the ports programs listen on in each running VPS of specs,
// for their reports (listening.go reads them from the machine's /proc).
func (m *vpsManager) listenings(specs []proto.VPSSpec) map[string][]proto.ListenPort {
	m.mu.Lock()
	var ids []string
	for _, s := range specs {
		if box, ok := boxFor(m.have, s); ok && box.State == "running" {
			ids = append(ids, s.ID)
		}
	}
	m.mu.Unlock()
	out := map[string][]proto.ListenPort{}
	for _, id := range ids {
		if _, err := m.netns(id); err != nil { // checks the process is still the VPS's
			continue
		}
		m.mu.Lock()
		c := m.pids[id]
		m.mu.Unlock()
		if ps, err := listening(c.pid); err == nil {
			out[id] = ps
		}
	}
	return out
}
