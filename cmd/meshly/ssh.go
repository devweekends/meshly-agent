package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"fyp/internal/tunnel"
)

// meshly ssh: log in to a VPS (decision 0020). A VPS has no address of its
// own (it runs on a machine behind someone's router), so ssh reaches it
// through the control plane: `meshly ssh --stdio NAME` is ssh's ProxyCommand,
// and carries the SSH connection over a WebSocket on port 443, with the saved
// session. The SSH server at the far end is the machine's agent, which lets in
// the keys on your account.
//
//	meshly ssh NAME [COMMAND]   log in (or run COMMAND), with your own ssh
//	meshly ssh config NAME      a ~/.ssh/config block, for plain ssh, scp and editors
//	meshly ssh --stdio NAME     what ssh runs as its ProxyCommand

func sshCmd(args []string) {
	if len(args) == 0 {
		die("usage: meshly ssh NAME [COMMAND] | meshly ssh config NAME")
	}
	switch args[0] {
	case "--stdio":
		if len(args) < 2 {
			die("usage: meshly ssh --stdio NAME")
		}
		sshStdio(args[1])
		return
	case "config":
		if len(args) < 2 {
			die("usage: meshly ssh config NAME")
		}
		v := vpsInfo(args[1])
		kh := pinHostKey(v)
		fmt.Print(sshConfigBlock(v.Name, kh))
		fmt.Fprintf(os.Stderr, "\nAdd that to ~/.ssh/config, then: ssh %s\n", alias(v.Name))
		return
	}
	v := vpsInfo(args[0])
	if !v.Reachable {
		die("%s is %s: it can be reached once it runs and its machine is online", v.Name, strings.ReplaceAll(v.Status, "_", " "))
	}
	if v.SSH.Keys == 0 {
		fmt.Fprintln(os.Stderr, "meshly: your account has no SSH keys: add your public key on the dashboard (VPS > SSH keys), or use its terminal")
	}
	kh := pinHostKey(v)
	// ssh's own options (-t, -i KEY, -o …) come right after the name, before
	// any command: ssh reads everything after the destination as the command.
	extra, command := splitSSHArgs(args[1:])
	sshArgs := append(sshOptions(v.Name, kh), extra...)
	sshArgs = append(sshArgs, "root@"+alias(v.Name))
	sshArgs = append(sshArgs, command...)
	c := exec.Command("ssh", sshArgs...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		die("ssh: %v (is OpenSSH installed?)", err)
	}
}

// splitSSHArgs separates ssh options given after the VPS's name (up to the
// first word that isn't one, or "--") from the command to run.
func splitSSHArgs(args []string) (opts, command []string) {
	const takeValue = "bBcDEeFIiJLlmOoPpQRSWw" // ssh options followed by a value
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return opts, args[i+1:]
		case len(a) < 2 || a[0] != '-':
			return opts, args[i:]
		}
		opts = append(opts, a)
		if len(a) == 2 && strings.ContainsRune(takeValue, rune(a[1])) && i+1 < len(args) {
			i++
			opts = append(opts, args[i])
		}
	}
	return opts, nil
}

type vpsDetails struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Reachable bool   `json:"reachable"`
	HostKey   string `json:"host_key"`
	SSH       struct {
		Keys int `json:"keys"`
	} `json:"ssh"`
}

func signedIn() config {
	c := loadConfig()
	if c.Server == "" || c.Token == "" {
		die("log in first: meshly login --server URL --email you@example.com")
	}
	return c
}

func vpsInfo(name string) vpsDetails {
	var v vpsDetails
	if err := call(signedIn(), "GET", "/api/v1/vps/"+url.PathEscape(name), nil, &v); err != nil {
		die("%s: %v", name, err)
	}
	return v
}

func alias(name string) string { return name + ".meshly" }

// knownHosts is meshly's own known_hosts file, holding the host key of each VPS
// as the control plane reports it.
func knownHosts() string { return filepath.Join(filepath.Dir(configPath()), "known_hosts") }

// pinHostKey writes the VPS's host key into meshly's known_hosts (replacing an
// older one under the same name: a VPS made again gets a new key) and returns
// the file.
func pinHostKey(v vpsDetails) string {
	kh := knownHosts()
	if v.HostKey == "" {
		return kh
	}
	var keep []string
	if b, err := os.ReadFile(kh); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if l != "" && !strings.HasPrefix(l, alias(v.Name)+" ") {
				keep = append(keep, l)
			}
		}
	}
	keep = append(keep, alias(v.Name)+" "+v.HostKey)
	os.MkdirAll(filepath.Dir(kh), 0o700)
	if err := os.WriteFile(kh, []byte(strings.Join(keep, "\n")+"\n"), 0o600); err != nil {
		die("%v", err)
	}
	return kh
}

// proxyCommand is how ssh starts this program to carry the connection.
func proxyCommand(name string) string {
	self, err := os.Executable()
	if err != nil {
		self = "meshly"
	}
	if strings.ContainsAny(self, " \t") {
		self = `"` + self + `"`
	}
	return self + " ssh --stdio " + name
}

// quoted puts a path with spaces (C:\Users\Zain Awan\…) in double quotes for
// ssh's options and config, which split on spaces.
func quoted(path string) string {
	if strings.ContainsAny(path, " \t") {
		return `"` + path + `"`
	}
	return path
}

func sshOptions(name, kh string) []string {
	return []string{"-o", "ProxyCommand=" + proxyCommand(name), "-o", "HostKeyAlias=" + alias(name),
		"-o", "UserKnownHostsFile=" + quoted(kh), "-o", "StrictHostKeyChecking=accept-new", "-o", "ServerAliveInterval=30"}
}

func sshConfigBlock(name, kh string) string {
	return fmt.Sprintf("Host %s\n  User root\n  HostKeyAlias %s\n  ProxyCommand %s\n  UserKnownHostsFile %s\n  ServerAliveInterval 30\n",
		alias(name), alias(name), proxyCommand(name), quoted(kh))
}

// sshStdio carries one SSH connection between stdin/stdout (ssh's end) and the
// control plane, which passes it to the VPS's machine.
func sshStdio(name string) {
	c := signedIn()
	u := strings.TrimSuffix(c.Server, "/")
	switch {
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + strings.TrimPrefix(u, "http://")
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+c.Token)
	h.Set("X-Meshly-Client", "cli")
	d := websocket.Dialer{HandshakeTimeout: 30 * time.Second, Proxy: http.ProxyFromEnvironment}
	ws, resp, err := d.Dial(u+"/api/v1/vps/"+url.PathEscape(name)+"/ssh", h)
	if err != nil {
		if resp != nil {
			var e map[string]string
			json.NewDecoder(resp.Body).Decode(&e)
			if e["error"] != "" {
				die("%s: %s", name, e["error"])
			}
			die("%s: the control plane said %s", name, resp.Status)
		}
		die("%s: %v", name, err)
	}
	conn := tunnel.Conn(ws)
	done := make(chan struct{}, 2)
	go func() { io.Copy(conn, os.Stdin); done <- struct{}{} }()
	go func() { io.Copy(os.Stdout, conn); done <- struct{}{} }()
	<-done
	conn.Close()
}
