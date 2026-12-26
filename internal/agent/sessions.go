package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andydunstall/yamux"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
	wire "github.com/devweekends/meshly-control-plane/pkg/tunnel"
)

// Sessions into this machine's VPSs (decision 0020). While the machine keeps a
// VPS, the agent keeps one WebSocket open to the control plane
// (proto.TunnelPath), with yamux on top, and the control plane opens a stream
// for each session:
//
//	pty  the dashboard's terminal: frames of typing, output and resizes
//	ssh  an SSH connection (`meshly ssh`): the agent is the SSH server, and
//	     lets in the VPS owner's keys only
//
// Either way the session is `podman exec` in the VPS's container, on a
// terminal of the agent's when one is asked for. When a session ends, its
// shell inside the container is hung up (SIGHUP), as sshd does on a dropped
// connection, so closed browser tabs leave no shells behind.

var errNoTunnelEndpoint = errors.New("the control plane has no tunnel endpoint (it predates VPSs)")

// tunnelURL is the control plane's tunnel address, ws:// or wss://.
func (a *Agent) tunnelURL() string {
	u := strings.TrimSuffix(a.cfg.CP, "/")
	switch {
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + strings.TrimPrefix(u, "http://")
	}
	return u + proto.TunnelPath
}

// wantTunnel: the machine keeps a VPS or a lab session, and is sharing.
func (a *Agent) wantTunnel() bool {
	a.mu.Lock()
	n := len(a.desired.VPS) + len(a.desired.Labs)
	a.mu.Unlock()
	return n > 0 && !a.paused.Load()
}

// tunnelLoop keeps the tunnel open while it is wanted, reconnecting with
// backoff when it drops.
func (a *Agent) tunnelLoop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		if !a.wantTunnel() {
			// A new VPS or lab session opens it at once: a lab restored from
			// its template is ready in well under a second.
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			case <-a.tunnelKick:
			}
			continue
		}
		began := time.Now()
		err := a.runTunnel(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > time.Minute {
			backoff = time.Second // it had been working: try again soon
		}
		if err == nil {
			continue // closed because it was no longer wanted
		}
		backoff = min(backoff, a.retryMax())
		wait := backoff + time.Duration(mrand.Int64N(int64(backoff)))
		if errors.Is(err, errNoTunnelEndpoint) {
			wait = 5 * time.Minute
		}
		log.Printf("tunnel: %v; trying again in %s", err, wait.Round(time.Second))
		sleepCtx(ctx, wait)
		backoff = min(backoff*2, a.retryMax())
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// runTunnel keeps one tunnel until it drops (an error) or is no longer wanted (nil).
func (a *Agent) runTunnel(ctx context.Context) error {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+a.id.Token)
	d := websocket.Dialer{HandshakeTimeout: 15 * time.Second, Proxy: http.ProxyFromEnvironment,
		ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10}
	ws, resp, err := d.DialContext(ctx, a.tunnelURL(), h)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return errNoTunnelEndpoint
		}
		if resp != nil {
			return fmt.Errorf("the control plane said %s", resp.Status)
		}
		return err
	}
	sess, err := yamux.Client(wire.Conn(ws), wire.Yamux())
	if err != nil {
		ws.Close()
		return err
	}
	defer sess.Close()
	log.Printf("tunnel: open, for sessions into this machine's VPSs")
	unwanted := make(chan struct{})
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				sess.Close()
				return
			case <-sess.CloseChan():
				return
			case <-t.C:
				if !a.wantTunnel() {
					close(unwanted)
					sess.Close()
					return
				}
			}
		}
	}()
	for {
		st, err := sess.Accept()
		if err != nil {
			select {
			case <-unwanted:
				log.Printf("tunnel: closed, no VPS here needs it")
				return nil
			default:
			}
			return fmt.Errorf("closed (%v)", err)
		}
		go a.serveStream(st)
	}
}

// serveStream answers one session the control plane opened.
func (a *Agent) serveStream(st net.Conn) {
	defer st.Close()
	st.SetDeadline(time.Now().Add(20 * time.Second))
	var open proto.TunnelOpen
	if err := wire.ReadLine(st, &open); err != nil {
		return
	}
	refuse := func(msg string) { wire.WriteLine(st, proto.TunnelReply{Error: msg}) }
	if open.Op == proto.TunnelLab {
		a.serveLab(st, open)
		return
	}
	spec, ok := a.vpsSpec(open.VPS)
	switch {
	case !ok:
		refuse("this machine doesn't keep that VPS")
		return
	case a.paused.Load():
		refuse("its machine's owner has paused sharing")
		return
	case spec.Power != proto.VPSOn || a.vps == nil || !a.vps.running(spec.ID):
		refuse("it isn't running on its machine right now")
		return
	}
	st.SetDeadline(time.Time{})
	if open.Op != proto.TunnelPort { // a link's visitors open many: not logged one by one
		log.Printf("vps %s: %s session for %s", spec.Name, open.Op, open.Who)
	}
	switch open.Op {
	case proto.TunnelPort:
		a.servePort(st, spec, open.Port)
	case proto.TunnelPTY:
		wire.WriteLine(st, proto.TunnelReply{OK: true})
		a.servePTY(st, spec, open)
	case proto.TunnelSSH:
		signer, err := a.vps.signer(spec)
		if err != nil {
			refuse("its SSH host key: " + err.Error())
			return
		}
		wire.WriteLine(st, proto.TunnelReply{OK: true})
		a.serveSSH(st, spec, signer)
	default:
		refuse("unknown session kind " + open.Op)
	}
}

// loginShell starts the VPS's best shell as a login shell, in the home folder.
const loginShell = `cd ~ 2>/dev/null; if command -v bash >/dev/null 2>&1; then exec bash -l; else exec sh -l; fi`

// hangUp hangs up what a session left running inside the container, as a
// dropped SSH connection does: SIGHUP to the session's shell (the child of its
// wrapper), then to the wrapper. The wrapper is the process that carries the
// session's mark ($1) and was started by exec (its parent is outside the
// container, so it shows as 0). A shell passes the hang-up on to its jobs;
// tmux and nohup survive it.
const hangUp = `S=$1; W=""
for d in /proc/[0-9]*; do
  tr '\000' '\n' < "$d/environ" 2>/dev/null | grep -qx "MESHLY_SESSION=$S" || continue
  set -- $(cat "$d/stat" 2>/dev/null); [ "$4" = 0 ] && W="$W ${d#/proc/}"
done
for w in $W; do
  for d in /proc/[0-9]*; do
    set -- $(cat "$d/stat" 2>/dev/null); [ "$4" = "$w" ] && kill -HUP "$1" 2>/dev/null
  done
  kill -HUP "$w" 2>/dev/null
done; exit 0`

// vpsWrapper runs a session's program ($1) with fd 3 closed, then writes its
// exit code to fd 3 and exits with it. The agent holds fd 3's other end, so it
// learns the moment the program ends. `podman exec` doesn't say so while its
// stdin is open, and an SSH client or a browser keeps stdin open for the whole
// session: measured with podman 5.7, `sleep 20 | podman exec -i C sh -c 'echo
// hi'` printed hi at once and returned after 20 s, and -it the same. Without
// this, `ssh vps command` would never return, nor a terminal whose shell exited.
const vpsWrapper = `sh -c "$1" 3>&-; c=$?; echo "$c" >&3; exit "$c"`

var vpsUserRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// vpsProc is a session's program in a VPS, run by `podman exec`.
type vpsProc struct {
	cmd *exec.Cmd
	// ended brings the program's exit code (-1: it didn't say) once it ended.
	// nil with Docker, whose exec returns by itself (and has no --preserve-fds).
	ended chan int
	r, w  *os.File // fd 3: read here, handed to the program
}

// vpsExec prepares a `podman exec` into the VPS: the login shell, or command.
// user "" or root is root; env are extra NAME=value pairs.
func (a *Agent) vpsExec(spec proto.VPSSpec, tty bool, term, session, user, command string, env []string) (*vpsProc, error) {
	args := []string{"exec", "-i"}
	if tty {
		args = append(args, "-t")
	}
	if user != "" && user != "root" {
		args = append(args, "--user", user)
	}
	if term == "" {
		term = "xterm-256color"
	}
	args = append(args, "-e", "TERM="+term, "-e", "MESHLY_SESSION="+session)
	for _, e := range env {
		args = append(args, "-e", e)
	}
	inner := loginShell
	if command != "" {
		inner = "cd ~ 2>/dev/null; " + command
	}
	p := &vpsProc{}
	if isDocker(a.cfg.RuntimeBin) {
		args = append(args, vpsContainer(spec.ID), "/bin/sh", "-c", inner)
	} else {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		p.r, p.w, p.ended = r, w, make(chan int, 1)
		args = append(args, "--preserve-fds", "1", vpsContainer(spec.ID), "/bin/sh", "-c", vpsWrapper, "meshly", inner)
	}
	p.cmd = exec.Command(a.cfg.RuntimeBin, args...)
	p.cmd.WaitDelay = 2 * time.Second // after it exits, don't wait for input that may never come
	if p.w != nil {
		p.cmd.ExtraFiles = []*os.File{p.w} // fd 3
	}
	return p, nil
}

// start runs the program; ended then reports its end.
func (p *vpsProc) start() error {
	err := p.cmd.Start()
	if p.w != nil {
		p.w.Close() // the program has its copy
	}
	if err != nil {
		if p.r != nil {
			p.r.Close()
		}
		return err
	}
	if p.r != nil {
		go func() {
			// The wrapper's line, not the end of the pipe: podman itself may hold
			// fd 3 open until it exits, and it waits for its stdin.
			var line []byte
			b := make([]byte, 1)
			for len(line) < 32 {
				if n, err := p.r.Read(b); n == 0 || err != nil || b[0] == '\n' {
					break
				}
				line = append(line, b[0])
			}
			p.r.Close()
			code, err := strconv.Atoi(strings.TrimSpace(string(line)))
			if err != nil {
				code = -1 // it ended without saying (hung up)
			}
			p.ended <- code
		}()
	}
	return nil
}

// quietFor waits until nothing was printed for a moment (last is the time of
// the last output, Unix ns), at most a second: the end of a program's output
// may still be on its way through podman when the program has ended.
func quietFor(last *atomic.Int64) {
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if time.Since(time.Unix(0, last.Load())) > 150*time.Millisecond {
			return
		}
	}
}

// waitTTY waits for a program on a terminal of the agent's (master) to end,
// and returns its exit code. When the wrapper says it ended, podman, still
// waiting on the terminal, is hung up so it exits too.
func waitTTY(p *vpsProc, master *os.File, lastOut *atomic.Int64) int {
	waited := make(chan error, 1)
	go func() { waited <- p.cmd.Wait() }()
	select {
	case err := <-waited:
		return exitCode(err)
	case code := <-p.ended:
		quietFor(lastOut)
		master.Close()
		err := p.finish(waited)
		if code < 0 {
			code = exitCode(err)
		}
		return code
	}
}

// finish waits a moment for podman to exit once its program has ended, then
// ends it: on a terminal it does not exit when that terminal is hung up
// (measured end to end: the session lasted until the client's input ended),
// and its program is gone already, so nothing is cut.
func (p *vpsProc) finish(waited <-chan error) error {
	select {
	case err := <-waited:
		return err
	case <-time.After(time.Second):
		p.cmd.Process.Kill()
		return <-waited
	}
}

// endSession hangs up what a session left running in the VPS.
func (a *Agent) endSession(spec proto.VPSSpec, session string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	exec.CommandContext(ctx, a.cfg.RuntimeBin, "exec", vpsContainer(spec.ID), "/bin/sh", "-c", hangUp, "sh", session).Run()
}

func sessionMark() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func exitCode(err error) int {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode()
	}
	return 255
}

// --- the dashboard's terminal

func (a *Agent) servePTY(st net.Conn, spec proto.VPSSpec, open proto.TunnelOpen) {
	var wmu sync.Mutex
	write := func(typ byte, p []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return wire.WriteFrame(st, typ, p)
	}
	exit := func(code int, reason string) {
		b, _ := json.Marshal(map[string]any{"code": code, "reason": reason})
		write(proto.TermExit, b)
	}
	master, tty, err := openPTY()
	if err != nil {
		exit(-1, err.Error())
		return
	}
	defer master.Close()
	size := wire.Size{Cols: open.Cols, Rows: open.Rows}
	if size.Cols == 0 || size.Rows == 0 {
		size = wire.Size{Cols: 80, Rows: 24}
	}
	size = size.Clamp()
	setPTYSize(master, size.Cols, size.Rows)
	session := sessionMark()
	proc, err := a.vpsExec(spec, true, "xterm-256color", session, "", "", nil)
	if err != nil {
		tty.Close()
		exit(-1, err.Error())
		return
	}
	onTTY(proc.cmd, tty)
	if err := proc.start(); err != nil {
		tty.Close()
		exit(-1, err.Error())
		return
	}
	tty.Close()
	defer a.endSession(spec, session)
	var lastOut atomic.Int64
	printed := make(chan struct{})
	go func() { // what the shell prints
		defer close(printed)
		buf := make([]byte, 32<<10)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				lastOut.Store(time.Now().UnixNano())
				if write(proto.TermData, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { // what is typed, and resizes
		for {
			typ, p, err := wire.ReadFrame(st)
			if err != nil {
				master.Close() // the browser left: hang up
				return
			}
			switch typ {
			case proto.TermData:
				master.Write(p)
			case proto.TermResize:
				var sz wire.Size
				if json.Unmarshal(p, &sz) == nil && sz.Cols > 0 && sz.Rows > 0 {
					sz = sz.Clamp()
					setPTYSize(master, sz.Cols, sz.Rows)
				}
			}
		}
	}()
	began := time.Now()
	code := waitTTY(proc, master, &lastOut)
	select { // the last of its output
	case <-printed:
	case <-time.After(2 * time.Second):
	}
	exit(code, "")
	log.Printf("vps %s: terminal ended after %s, exit code %d", spec.Name, time.Since(began).Round(100*time.Millisecond), code)
}

// --- SSH

// serveSSH is an SSH server on one stream, for one VPS: the owner's keys log
// in, and each session runs inside the VPS's container.
func (a *Agent) serveSSH(st net.Conn, spec proto.VPSSpec, signer ssh.Signer) {
	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-Meshly",
		MaxAuthTries:  6,
		PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			// The keys as the control plane last listed them: a key removed a
			// moment ago no longer gets in.
			cur, ok := a.vpsSpec(spec.ID)
			if ok {
				for _, line := range cur.Keys {
					pk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
					if err == nil && bytes.Equal(pk.Marshal(), k.Marshal()) {
						return &ssh.Permissions{Extensions: map[string]string{"fp": ssh.FingerprintSHA256(k)}}, nil
					}
				}
			}
			return nil, fmt.Errorf("key %s is not one of this VPS owner's keys", ssh.FingerprintSHA256(k))
		},
	}
	cfg.AddHostKey(signer)
	st.SetDeadline(time.Now().Add(time.Minute)) // the handshake and login
	conn, chans, reqs, err := ssh.NewServerConn(st, cfg)
	if err != nil {
		log.Printf("vps %s: ssh: %v", spec.Name, err)
		return
	}
	st.SetDeadline(time.Time{})
	defer conn.Close()
	user := conn.User()
	log.Printf("vps %s: ssh login as %s with key %s", spec.Name, user, conn.Permissions.Extensions["fp"])
	go ssh.DiscardRequests(reqs) // keepalives and the like; remote forwarding (-R) is not offered
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
		case "direct-tcpip": // ssh -L, to the VPS's own loopback (vpsports.go)
			go a.sshForward(spec, nc)
			continue
		default:
			nc.Reject(ssh.Prohibited, "only shells, commands and ssh -L to the VPS's own ports are offered here")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go a.sshSession(spec, user, ch, chReqs)
	}
}

type ptyRequest struct {
	Term                      string
	Cols, Rows, Width, Height uint32
	Modes                     string
}

type windowChange struct {
	Cols, Rows, Width, Height uint32
}

// sftpServer finds the VPS's sftp-server: modern scp and sftp need it.
const sftpServer = `for p in /usr/lib/openssh/sftp-server /usr/libexec/openssh/sftp-server /usr/lib/ssh/sftp-server /usr/libexec/sftp-server; do
  [ -x "$p" ] && exec "$p"
done
echo "sftp: this VPS has no sftp-server: install it (apt install openssh-sftp-server), or use scp -O" >&2; exit 127`

// sshSession serves one SSH session channel: an optional terminal, then one
// shell, command or sftp.
func (a *Agent) sshSession(spec proto.VPSSpec, user string, ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	if !vpsUserRe.MatchString(user) {
		fmt.Fprintf(ch.Stderr(), "%q is not a user name this VPS could have: log in as root\r\n", user)
		return
	}
	var pty *ptyRequest
	var env []string
	var mmu sync.Mutex
	var master *os.File // the session's terminal, once its shell started on one
	setMaster := func(m *os.File) { mmu.Lock(); master = m; mmu.Unlock() }
	session := sessionMark()
	done := make(chan int, 1)
	started := false
	began := time.Now()
	for {
		select {
		case req, ok := <-reqs:
			if !ok {
				if !started {
					return
				}
				reqs = nil // the client closed the channel: wait for the program to end
				mmu.Lock()
				if master != nil {
					master.Close() // hang up its terminal
				}
				mmu.Unlock()
				continue
			}
			switch req.Type {
			case "pty-req":
				var p ptyRequest
				if started || ssh.Unmarshal(req.Payload, &p) != nil {
					req.Reply(false, nil)
					continue
				}
				pty = &p
				req.Reply(true, nil)
			case "window-change":
				var wc windowChange
				if ssh.Unmarshal(req.Payload, &wc) == nil {
					mmu.Lock()
					if master != nil {
						sz := wire.Size{Cols: int(wc.Cols), Rows: int(wc.Rows)}.Clamp()
						setPTYSize(master, sz.Cols, sz.Rows)
					}
					mmu.Unlock()
				}
				if req.WantReply {
					req.Reply(true, nil)
				}
			case "env":
				var e struct{ Name, Value string }
				ok := ssh.Unmarshal(req.Payload, &e) == nil && (e.Name == "LANG" || strings.HasPrefix(e.Name, "LC_")) &&
					envKeyOK(e.Name) && !strings.ContainsAny(e.Value, "\n\x00") && len(e.Value) < 256 && len(env) < 16
				if ok {
					env = append(env, e.Name+"="+e.Value)
				}
				req.Reply(ok, nil)
			case "shell", "exec", "subsystem":
				if started {
					req.Reply(false, nil)
					continue
				}
				command := ""
				switch req.Type {
				case "exec":
					var e struct{ Command string }
					if ssh.Unmarshal(req.Payload, &e) != nil || strings.ContainsRune(e.Command, 0) {
						req.Reply(false, nil)
						continue
					}
					command = e.Command
				case "subsystem":
					var e struct{ Name string }
					if ssh.Unmarshal(req.Payload, &e) != nil || e.Name != "sftp" {
						req.Reply(false, nil)
						continue
					}
					command, pty = sftpServer, nil
				}
				started = true
				req.Reply(true, nil)
				p, cmdline := pty, command
				go func() { done <- a.runSSH(spec, user, ch, p, env, cmdline, session, setMaster) }()
			default:
				if req.WantReply {
					req.Reply(false, nil)
				}
			}
		case code := <-done:
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
			log.Printf("vps %s: ssh session ended after %s, exit code %d", spec.Name, time.Since(began).Round(100*time.Millisecond), code)
			return
		}
	}
}

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

func envKeyOK(name string) bool { return envNameRe.MatchString(name) }

// runSSH runs one SSH session's program in the VPS and returns its exit code.
func (a *Agent) runSSH(spec proto.VPSSpec, user string, ch ssh.Channel, pty *ptyRequest, env []string, command, session string, setMaster func(*os.File)) int {
	defer a.endSession(spec, session)
	if pty == nil {
		return a.runSSHPlain(spec, user, ch, env, command, session)
	}
	proc, err := a.vpsExec(spec, true, pty.Term, session, user, command, env) // command "" is the login shell
	if err != nil {
		fmt.Fprintf(ch.Stderr(), "could not start: %v\r\n", err)
		return 255
	}
	master, tty, err := openPTY()
	if err != nil {
		fmt.Fprintf(ch.Stderr(), "no terminal: %v\r\n", err)
		return 255
	}
	defer master.Close()
	sz := wire.Size{Cols: int(pty.Cols), Rows: int(pty.Rows)}
	if sz.Cols == 0 || sz.Rows == 0 {
		sz = wire.Size{Cols: 80, Rows: 24}
	}
	sz = sz.Clamp()
	setPTYSize(master, sz.Cols, sz.Rows)
	onTTY(proc.cmd, tty)
	if err := proc.start(); err != nil {
		tty.Close()
		fmt.Fprintf(ch.Stderr(), "could not start: %v\r\n", err)
		return 255
	}
	tty.Close()
	setMaster(master)
	go io.Copy(master, ch) // typing; ends when the channel closes
	var lastOut atomic.Int64
	printed := make(chan struct{})
	go func() {
		defer close(printed)
		buf := make([]byte, 32<<10)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				lastOut.Store(time.Now().UnixNano())
				if _, werr := ch.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	code := waitTTY(proc, master, &lastOut)
	select {
	case <-printed:
	case <-time.After(2 * time.Second):
	}
	return code
}

// runSSHPlain runs a command with no terminal (ssh vps command, scp, sftp): its
// input, output and errors are the channel's, byte for byte.
func (a *Agent) runSSHPlain(spec proto.VPSSpec, user string, ch ssh.Channel, env []string, command, session string) int {
	proc, err := a.vpsExec(spec, false, "", session, user, command, env)
	if err != nil {
		fmt.Fprintf(ch.Stderr(), "could not start: %v\n", err)
		return 255
	}
	stdin, err := proc.cmd.StdinPipe()
	if err != nil {
		fmt.Fprintf(ch.Stderr(), "could not start: %v\n", err)
		return 255
	}
	proc.cmd.Stdout, proc.cmd.Stderr = ch, ch.Stderr()
	if err := proc.start(); err != nil {
		fmt.Fprintf(ch.Stderr(), "could not start: %v\n", err)
		return 255
	}
	go func() {
		io.Copy(stdin, ch) // until the client's input ends (it may never)
		stdin.Close()
	}()
	waited := make(chan error, 1)
	go func() { waited <- proc.cmd.Wait() }()
	select {
	case err := <-waited:
		return exitCode(err)
	case code := <-proc.ended:
		stdin.Close() // podman, still waiting for input, now ends; Wait sends the rest of the output first
		err := proc.finish(waited)
		if code < 0 {
			code = exitCode(err)
		}
		return code
	}
}
