// Command meshly is the provider CLI for Linux servers: it joins a server to
// the platform's pool (community cloud or an organization's) and manages the
// agent it installs as a systemd service. On any computer (Linux, macOS,
// Windows) it also logs people in to their VPSs: login and ssh.
//
//	meshly login  [--server URL]                           save a session, allowed in the browser (device.go)
//	meshly login  --email you@org.com                      or with a password
//	meshly join   [--server URL] [--key KEY] [--name N] [--cpu M] [--mem MB]
//	              KEY is your server key in an organization (your Servers page)
//	              or a join key from the dashboard; without --key, the saved
//	              session promises capacity first. Asks how much CPU and memory
//	              to share unless --cpu and --mem say.
//	meshly join   --builder --key KEY [--server URL] [--name N]
//	              a builder, with its key from Admin > Builders: builds apps
//	              from source with Docker and Railpack, runs no apps
//	meshly status                                          what the local agent says
//	meshly limits --cpu M --mem MB                         change what is shared
//	meshly pause | resume                                  stop / start taking work (a pause outlives restarts)
//	meshly leave                                           stop sharing and remove the agent service (leave.go)
//	meshly leave --everything [--dry-run] [--yes]         take Meshly off this server for good: the platform, containers, disks, files
//	meshly update [--labs]                                 the newest agent and CLI (update.go)
//	meshly autoupdate on | off                             whether this server keeps itself current (update.go)
//	meshly logs                                            follow the agent's log
//	meshly ssh NAME [COMMAND]                              log in to one of your VPSs (ssh.go)
//	meshly ssh config NAME                                 a ~/.ssh/config block for plain ssh
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/version"
)

const (
	localAPI = "http://127.0.0.1:7070"
	// buildkitImage runs the BuildKit that Railpack builds on, on a builder.
	buildkitImage = "moby/buildkit:v0.34.1"
	// binfmtImage registers QEMU with the kernel, so a builder can run ARM
	// programs and build apps for ARM too (Macs and ARM servers run them).
	// Pinned by digest, since it runs privileged.
	binfmtImage = "tonistiigi/binfmt:qemu-v10.2.3@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0"
)

// layout is where a server's agent lives. The CLI was called ccloud until
// 2026-11-23 (decision 0033): a server that joined then keeps its agent where
// ccloud put it, and meshly manages it there; a server that joins now gets the
// new names. The state folder isn't /var/lib/meshly-agent: the desktop app's
// agent in WSL keeps its identity there.
type layout struct{ bin, env, unit, state, service string }

var (
	newLayout = layout{"/usr/local/bin/meshly-agent", "/etc/meshly-agent/agent.env",
		"/etc/systemd/system/meshly-agent.service", "/var/lib/meshly-server", "meshly-agent"}
	oldLayout = layout{"/usr/local/bin/ccloud-agent", "/etc/ccloud/agent.env",
		"/etc/systemd/system/ccloud-agent.service", "/var/lib/ccloud-agent", "ccloud-agent"}
	installed = whichLayout()

	agentBin, agentEnv, unitFile = installed.bin, installed.env, installed.unit
	stateDir, serviceName        = installed.state, installed.service
)

// whichLayout: the new one, unless this server's agent was installed by ccloud.
func whichLayout() layout {
	if _, err := os.Stat(newLayout.unit); err != nil {
		if _, err := os.Stat(oldLayout.unit); err == nil {
			return oldLayout
		}
	}
	return newLayout
}

type config struct {
	Server string `json:"server"`
	Email  string `json:"email"`
	Token  string `json:"token"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "/root/.config"
	}
	return filepath.Join(dir, "meshly", "config.json")
}

// loadConfig reads the saved session, or the one ccloud saved before the
// rename (the next save writes it under meshly).
func loadConfig() config {
	var c config
	b, err := os.ReadFile(configPath())
	if err != nil {
		b, err = os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(configPath())), "ccloud", "config.json"))
	}
	if err == nil {
		json.Unmarshal(b, &c)
	}
	return c
}

func saveConfig(c config) error {
	os.MkdirAll(filepath.Dir(configPath()), 0o700)
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(configPath(), b, 0o600)
}

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "meshly: "+format+"\n", a...)
	os.Exit(1)
}

// call sends JSON to the control plane with the saved session, decoding the answer into out.
func call(c config, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, strings.TrimSuffix(c.Server, "/")+path, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Meshly-Client", "cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var e map[string]string
		json.NewDecoder(resp.Body).Decode(&e)
		return fmt.Errorf("%s: %s", resp.Status, e["error"])
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func local(method, path string, in any) (map[string]any, error) {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, localAPI+path, body)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("the agent is not running here (%v)", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != 200 {
		return out, fmt.Errorf("%v", out["error"])
	}
	return out, nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println(strings.TrimSpace(usage))
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "join", "status", "limits", "pause", "resume", "labs", "leave", "logs", "update", "autoupdate":
		if runtime.GOOS != "linux" {
			die("meshly %s is for Linux servers, which join the pool. On this computer, meshly logs you in to your VPSs: meshly login, then meshly ssh NAME", cmd)
		}
	}
	switch cmd {
	case "version", "--version", "-v":
		fmt.Println("meshly", version.String())
	case "login":
		login(args)
	case "join":
		join(args)
	case "status":
		status()
	case "limits":
		limits(args)
	case "pause", "resume":
		if _, err := local("POST", "/local/"+cmd, nil); err != nil {
			die("%v", err)
		}
		if cmd == "pause" {
			fmt.Println("sharing is paused, and stays paused after a restart, until meshly resume")
		} else {
			fmt.Println("sharing is on again")
		}
	case "labs":
		labsCmd(args)
	case "update":
		update(args) // update.go
	case "autoupdate":
		autoUpdateCmd(args) // update.go
	case "leave":
		leave(args) // leave.go
	case "logs":
		c := exec.Command("journalctl", "-u", serviceName, "-n", "100", "-f")
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		c.Run()
	case "ssh":
		sshCmd(args)
	default:
		fmt.Println(strings.TrimSpace(usage))
		os.Exit(2)
	}
}

const usage = `
meshly: join this Linux server to the platform's pool, and reach your VPSs
from any computer (Linux, macOS, Windows: login and ssh).

  meshly login  [--server URL]                          sign in in the browser
  meshly login  --email you@org.com                     or with a password
  meshly join   [--server URL] [--key KEY] [--name NAME] [--cpu MILLICORES] [--mem MB]
                without --key, allow this computer in the browser
  meshly join   --builder --key KEY [--server URL] [--name NAME]
  meshly status | limits --cpu M --mem MB | pause | resume | logs
  meshly pause | resume                                 stop taking work for a while (apps move elsewhere), or start again
  meshly leave                                          stop sharing: the agent stops for good, its files stay
  meshly leave --everything [--dry-run] [--yes]         take Meshly off this server: tells the platform, deletes containers, disks, files
  meshly update [--labs]                                the newest agent and CLI from the platform (--labs: the lab tools too)
  meshly autoupdate on | off                            keep this server current by itself (on unless turned off)
  meshly labs on | off                                  run Edorax learners' labs here (and no apps), or stop
  meshly labs disk GB                                   the most disk prepared labs may take here
  meshly labs internet on | off                         agent sandboxes here reach websites through Meshly's gateway (on, the default), or not
  meshly labs pvm                                       labs on an x86-64 server without hardware virtualization (PVM's kernel; a reboot)
  meshly ssh NAME [COMMAND] | ssh config NAME          your VPSs (after meshly login)
  meshly version                                        which release this is
`

// labsCmd: meshly labs on|off. With on, this server runs lab sessions for
// Edorax's learners, each in its own small VMs with no internet, and no apps;
// its owner earns credits for them as for apps. Off ends the sessions here.
// meshly labs disk GB sets how much disk the prepared labs may take.
// meshly labs internet on|off: whether agent sandboxes here may reach the
// websites they list, through the agent's filter and Meshly's gateway (on by
// default; decisions 0049, 0081).
func labsCmd(args []string) {
	if len(args) == 2 && args[0] == "internet" && (args[1] == "on" || args[1] == "off") {
		labsInternet(args[1] == "on")
		return
	}
	if len(args) > 0 && args[0] == "disk" {
		labsDiskCmd(args[1:])
		return
	}
	if len(args) > 0 && args[0] == "pvm" {
		labsPVM(args[1:]) // labspvm.go
		return
	}
	if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
		die("usage: meshly labs on | off | disk GB | internet on | internet off | pvm")
	}
	st, err := local("POST", "/local/labs", map[string]bool{"share": args[0] == "on"})
	if err != nil {
		die("%v", err)
	}
	if args[0] == "on" {
		fmt.Println("this server now runs Edorax's labs and no apps; you earn credits for every minute a lab runs here")
		if p, _ := st["paused"].(bool); p {
			fmt.Println("sharing is paused: labs start once you run meshly resume")
		}
		return
	}
	fmt.Println("this server no longer runs labs: its lab sessions ended, and it takes apps again")
}

// labsInternet: meshly labs internet on|off.
func labsInternet(on bool) {
	st, err := local("POST", "/local/labs/internet", map[string]bool{"internet": on})
	if err != nil {
		die("%v", err)
	}
	if !on {
		fmt.Println("agent sandboxes here no longer reach the internet: the running ones lost it within seconds (meshly labs internet on gives it back)")
		return
	}
	fmt.Println("agent sandboxes here reach the websites each one lists, through this server's filter and Meshly's gateway: websites (ports 80 and 443) only, never your own network")
	fmt.Println("websites see the gateway's address, never yours; your connection carries only the encrypted tunnel to it")
	if labs, _ := st["labs"].(map[string]any); labs != nil && labs["share"] != true {
		fmt.Println("this server doesn't run labs yet: sandboxes come once you run meshly labs on")
	}
}

func login(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	server := fs.String("server", "", "the platform's address (default "+defaultServer+")")
	email := fs.String("email", "", "sign in with this account's password instead of in the browser")
	fs.Parse(args)
	*server = serverOr(*server, loadConfig().Server)
	if *email == "" {
		// In the browser (device.go): any way the account signs in works there.
		out := allowInBrowser(*server, map[string]any{"purpose": "login", "os": osName()})
		token, _ := out["token"].(string)
		c := config{Server: *server, Email: fmt.Sprint(out["email"]), Token: token}
		if token == "" {
			die("the platform sent no session")
		}
		if err := saveConfig(c); err != nil {
			die("%v", err)
		}
		cloud, _ := out["org_name"].(string)
		if cloud == "" {
			cloud = "the community cloud"
		}
		fmt.Printf("logged in as %s (%s)\n", c.Email, cloud)
		return
	}
	fmt.Print("password: ")
	pw := readPassword()
	c := config{Server: strings.TrimSuffix(*server, "/"), Email: *email}
	var reply struct {
		Token string `json:"token"`
		User  struct {
			Role    string `json:"role"`
			OrgName string `json:"org_name"`
		} `json:"user"`
	}
	if err := call(c, "POST", "/api/v1/auth/login", map[string]string{"email": *email, "password": pw}, &reply); err != nil {
		die("log in: %v", err)
	}
	c.Token = reply.Token
	if err := saveConfig(c); err != nil {
		die("%v", err)
	}
	cloud := reply.User.OrgName
	if cloud == "" {
		cloud = "the community cloud"
	}
	fmt.Printf("logged in as %s (%s, %s)\n", *email, reply.User.Role, cloud)
}

// readPassword reads a line without showing it as it is typed (the
// terminal's echo is off meanwhile, and on again even after Ctrl+C). It
// used to run stty without the terminal as its input, which failed
// silently: the password showed.
func readPassword() string {
	restore := noEcho()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	go func() {
		if _, ok := <-stop; ok {
			restore()
			fmt.Println()
			os.Exit(130)
		}
	}()
	s, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	signal.Stop(stop)
	close(stop)
	restore()
	fmt.Println()
	return strings.TrimSpace(s)
}

// vpsTools gets a server ready for VPSs, installing what is missing:
// xfsprogs, for the store that clones their disks (decision 0021); nftables,
// for the guardrails that keep them, and community apps, off the network
// around the server;
// wireguard-tools, for their tunnels to Meshly's gateways (decision 0044);
// and a range of user ids for their own user namespaces, where root inside is
// nobody on the server. Without them the server still joins and runs apps.
func vpsTools() {
	for _, p := range []struct{ bin, pkg, without string }{
		{"mkfs.xfs", "xfsprogs", "this server can't host VPSs (apps are fine)"},
		{"nft", "nftables", "apps and VPSs here aren't kept off the network around this server"},
		{"wg", "wireguard-tools", "VPSs here can't join Meshly's private network"},
	} {
		if has(p.bin) {
			continue
		}
		var cmd *exec.Cmd
		switch {
		case has("apt-get"):
			cmd = exec.Command("apt-get", "install", "-y", p.pkg)
			cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		case has("dnf"):
			cmd = exec.Command("dnf", "install", "-y", p.pkg)
		case has("yum"):
			cmd = exec.Command("yum", "install", "-y", p.pkg)
		}
		if cmd != nil {
			fmt.Printf("installing %s (for VPSs)…\n", p.pkg)
			out, err := cmd.CombinedOutput()
			if err == nil {
				continue
			}
			fmt.Fprintf(os.Stderr, "%s\n", lastLine(string(out)))
		}
		fmt.Fprintf(os.Stderr, "warning: %s is not installed, so %s. Install it and restart the agent: apt install %s, or dnf install %s\n",
			p.pkg, p.without, p.pkg, p.pkg)
	}
	if err := subIDs(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: VPSs here run without user namespaces of their own: %v\n", err)
	}
}

// subIDRange is the user and group ids Podman gives VPSs' user namespaces
// (--userns=auto, which takes them from the user "containers"): the range in
// Podman's own examples, far above any account's.
const subIDRange = "containers:2147483647:2147483648"

// subIDs adds subIDRange to /etc/subuid and /etc/subgid, unless they have a
// range for "containers" already.
func subIDs() error { return addSubIDs("/etc/subuid", "/etc/subgid") }

func addSubIDs(files ...string) error {
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if slices.ContainsFunc(strings.Split(string(b), "\n"), func(l string) bool { return strings.HasPrefix(l, "containers:") }) {
			continue
		}
		add := subIDRange + "\n"
		if len(b) > 0 && !strings.HasSuffix(string(b), "\n") {
			add = "\n" + add
		}
		fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, err = fh.WriteString(add)
		if cerr := fh.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func has(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

func join(args []string) {
	saved := loadConfig()
	host, _ := os.Hostname()
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	server := fs.String("server", "", "the platform's address (default "+defaultServer+")")
	key := fs.String("key", "", "your server key in an organization, or a join key from the dashboard (without it, you allow this computer in the browser)")
	name := fs.String("name", host, "this server's name in the dashboard")
	cpu := fs.Int("cpu", 0, "CPU to share, in millicores (1000 = one core); asked when not given")
	mem := fs.Int("mem", 0, "memory to share, in MB; asked when not given")
	builder := fs.Bool("builder", false, "join as a builder, with its key from Admin > Builders: builds apps from source with Docker and Railpack, runs no apps")
	fs.Parse(args)
	if os.Geteuid() != 0 {
		die("join installs a system service: run it with sudo")
	}
	*server = serverOr(*server, saved.Server)
	if _, err := exec.LookPath("systemctl"); err != nil {
		die("this server has no systemd: the agent runs as a systemd service")
	}
	var railpack string
	if *builder {
		if *key == "" {
			die("a builder joins with its key from Admin > Builders")
		}
		if runtime.GOARCH != "amd64" { // what it builds must run on x86 machines: it would get no work
			die("a builder must be an x86-64 server (this one is %s); an ARM server can share apps: run meshly join without --builder", runtime.GOARCH)
		}
		railpack = builderTools()
		*cpu, *mem = most() // a builder shares nothing: builds use what the machine has
	} else {
		if _, err := exec.LookPath("podman"); err != nil {
			die("podman is not installed: install it first (apt install podman, or dnf install podman)")
		}
		vpsTools()
		*cpu, *mem = askShare(*cpu, *mem)
	}
	c := config{Server: *server, Token: saved.Token}
	if saved.Server != "" && strings.TrimSuffix(saved.Server, "/") != *server {
		c.Token = "" // a session for another platform
	}
	// Everything that needs no account comes first, so the agent starts as
	// soon as the person allows this computer in the browser.
	var jc struct {
		TunnelURL string `json:"tunnel_url"`
	}
	if err := call(config{Server: c.Server}, "GET", "/api/v1/join-config", nil, &jc); err != nil || jc.TunnelURL == "" {
		die("could not read the platform's tunnel address: %v", err)
	}
	rejoinCheck(c.Server, *key != "") // rejoin.go: a removed server joins again as a new machine
	fmt.Println("downloading the agent…")
	if err := download(c.Server+"/download/agent-linux-"+runtime.GOARCH, agentBin); err != nil {
		die("download the agent: %v", err)
	}
	if !*builder {
		labTools(c.Server) // labs.go: for Edorax's labs, when the owner says so
	}
	// The owner's own computer (no key from an organization or for a builder):
	// after it joins, they may share it with Edorax's labs, and its page opens.
	owner := *key == ""
	if *key == "" && c.Token == "" {
		// Allowed in the browser (device.go): the page shows this computer's
		// name and what it shares, and gives a key once the person allows it.
		out := allowInBrowser(*server, map[string]any{"purpose": "join", "name": *name, "cpu_milli": *cpu, "mem_mb": *mem, "os": osName()})
		*key, _ = out["key"].(string)
		if *key == "" {
			die("the platform sent no key")
		}
	}
	if *key == "" {
		var out struct {
			Join struct {
				Key string `json:"key"`
			} `json:"join"`
		}
		if err := call(c, "POST", "/api/v1/capacity", map[string]any{"name": *name, "cpu_milli": *cpu, "mem_mb": *mem}, &out); err != nil {
			die("promise capacity: %v", err)
		}
		*key = out.Join.Key
		fmt.Printf("promised %d mCPU and %d MB as %q\n", *cpu, *mem, *name)
	}
	os.MkdirAll(filepath.Dir(agentEnv), 0o700)
	env := fmt.Sprintf("CP=%s\nPIKO_URL=%s\nKEY=%s\nNAME=%s\nCPU=%d\nMEM=%d\n", c.Server, jc.TunnelURL, *key, *name, *cpu, *mem)
	if err := os.WriteFile(agentEnv, []byte(env), 0o600); err != nil {
		die("%v", err)
	}
	// KillMode=process: stopping the agent stops the agent only. Podman's
	// conmon, which watches each VPS's container, starts in the agent's group;
	// by default systemd killed it too, after 90 s, while the VPSs' disks
	// waited for the next agent (incident 2026-12-24). Builders host no VPSs.
	what, after, service, flags := "shares this server's capacity", "network-online.target", "KillMode=process\n", ""
	if *builder {
		what, after = "builds apps from source (a builder)", "network-online.target docker.service\nRequires=docker.service"
		// The kernel forgets QEMU at each boot: register it again first. A
		// failure only means x86 builds alone, so it doesn't stop the agent.
		service = "Environment=BUILDKIT_HOST=docker-container://buildkit\n" +
			"ExecStartPre=-/usr/bin/env docker run --rm --privileged " + binfmtImage + " --install arm64\n"
		flags = " -runtime docker -railpack " + railpack
	}
	unit := `[Unit]
Description=Meshly agent: ` + what + `
After=` + after + `
Wants=network-online.target

[Service]
EnvironmentFile=` + agentEnv + `
` + service + `ExecStart=` + agentBin + ` -cp ${CP} -piko-url ${PIKO_URL} -key ${KEY} -name ${NAME} -cpu ${CPU} -mem ${MEM} -state-dir ` + stateDir + ` -local 127.0.0.1:7070` + flags + `
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`
	if err := os.WriteFile(unitFile, []byte(unit), 0o644); err != nil {
		die("%v", err)
	}
	if forgot, err := forgetOffer(stateDir); err != nil {
		fmt.Fprintf(os.Stderr, "warning: the agent may keep the share set earlier (meshly limits or the app), or stay paused (then run meshly resume): %v\n", err)
	} else if forgot {
		fmt.Println("this share replaces the one set earlier with meshly limits or the app")
	}
	for _, a := range [][]string{{"daemon-reload"}, {"enable", "--now", serviceName}, {"restart", serviceName}} {
		if out, err := exec.Command("systemctl", a...).CombinedOutput(); err != nil {
			die("systemctl %s: %v: %s", strings.Join(a, " "), err, out)
		}
	}
	fmt.Println("agent installed and started; waiting for it to join…")
	for i := 0; i < 20; i++ {
		time.Sleep(time.Second)
		if st, err := local("GET", "/local/status", nil); err == nil && st["last_sync_ok"] != nil && st["last_sync_ok"].(float64) > 0 {
			fmt.Printf("joined as %v: it now shows in the dashboard\n", st["machine_id"])
			if owner {
				afterJoin(c.Server, st)
			} else if labsPossible(st) && !*builder {
				fmt.Println("it can run Edorax's labs: meshly labs on lets Edorax's learners use it")
			}
			return
		}
	}
	fmt.Println("the agent is running but has not synced yet: see meshly logs")
}

// afterJoin, for the owner's own computer: whether to share it with Edorax's
// labs too (asked when it can run them and there is a terminal to answer in),
// then its page in the dashboard, which shows its compute.
func afterJoin(server string, st map[string]any) {
	if labsPossible(st) {
		if interactive() {
			fmt.Print("\nShare this computer with Edorax's labs too? Learners' hands-on labs then run here instead of apps,\nand you earn credits while they run. [y/N] ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if a := strings.ToLower(strings.TrimSpace(line)); a == "y" || a == "yes" {
				if _, err := local("POST", "/local/labs", map[string]bool{"share": true}); err != nil {
					fmt.Fprintf(os.Stderr, "warning: labs were not switched on (%v): try meshly labs on\n", err)
				} else {
					fmt.Println("it now runs Edorax's labs instead of apps; meshly labs off stops that")
				}
			} else {
				fmt.Println("it shares apps; meshly labs on shares it with Edorax's labs at any time")
			}
		} else {
			fmt.Println("it can run Edorax's labs: meshly labs on lets Edorax's learners use it")
		}
	}
	page := fmt.Sprintf("%s/provide/%v", server, st["machine_id"])
	if openBrowser(page) {
		fmt.Println("\nyour browser shows this computer's page, with what it shares and earns:\n  " + page)
	} else {
		fmt.Println("\nthis computer's page, with what it shares and earns:\n  " + page)
	}
}

// labsDownloadsLine says how far the labs' downloads are: learners' labs
// come here once they are done ("" from an agent that doesn't say).
func labsDownloadsLine(labs map[string]any) string {
	d, _ := labs["downloads"].(map[string]any)
	if d == nil {
		return ""
	}
	have, _ := d["have"].(float64)
	total, _ := d["total"].(float64)
	line := fmt.Sprintf("%.0f of %.0f labs' images here", have, total)
	if failed, _ := d["failed"].(float64); failed > 0 {
		line += fmt.Sprintf(", %.0f failed (tried again later)", failed)
	}
	switch w, _ := d["waiting"].(string); {
	case w != "":
		return line + "; stopped: " + w + " (the rest download when a lab starts)"
	case d["ready"] == true:
		return line
	}
	if doing, _ := d["doing"].(string); doing != "" {
		line += "; now " + doing
	}
	return line + "; learners' labs come here once this is done"
}

// labsPossible says the agent can run Edorax's labs here (its local status).
func labsPossible(st map[string]any) bool {
	l, _ := st["labs"].(map[string]any)
	p, _ := l["possible"].(bool)
	return p
}

// interactive says a person can answer questions: the input is a terminal.
func interactive() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// most is the most this server can share: all but the system's reserve (a
// tenth of the cores; the larger of 512 MB and a tenth of the memory), as the
// platform caps it too.
func most() (int, int) {
	cores, total := runtime.NumCPU()*1000, memTotalMB()
	return cores - cores/10, total - max(512, total/10)
}

// forgetOffer drops the offer the owner saved later (meshly limits, or the
// app: the agent's owner.json, internal/agent/localapi.go) and a pause, which
// meshly leave makes too, so the agent starts, and shares, with what join just
// asked for. Join is the owner's newer choice. The
// file's other choices, such as sharing with Edorax's labs, stay. It says
// whether there was an offer to drop.
func forgetOffer(dir string) (bool, error) {
	p := filepath.Join(dir, "owner.json")
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var c map[string]json.RawMessage
	if err := json.Unmarshal(b, &c); err != nil {
		return false, fmt.Errorf("%s: %v", p, err)
	}
	_, cpu := c["cpu_milli"]
	_, mem := c["mem_mb"]
	if _, paused := c["paused"]; !cpu && !mem && !paused {
		return false, nil
	}
	delete(c, "cpu_milli")
	delete(c, "mem_mb")
	delete(c, "paused")
	b, _ = json.MarshalIndent(c, "", "  ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return false, err
	}
	return cpu || mem, os.Rename(tmp, p)
}

// askShare asks how much of the server to share, after saying what it has.
// Without a terminal (a script), or with --cpu and --mem, nothing is asked.
func askShare(cpu, mem int) (int, int) {
	maxCPU, maxMem := most()
	if interactive() && (cpu == 0 || mem == 0) {
		fmt.Printf("This server has %d cores and %.1f GB of memory. It can share up to %g cores and %.1f GB; the rest stays for the system.\n",
			runtime.NumCPU(), float64(memTotalMB())/1024, float64(maxCPU)/1000, float64(maxMem)/1024)
		in := bufio.NewReader(os.Stdin)
		if cpu == 0 {
			cpu = int(ask(in, "CPU cores to share", float64(maxCPU)/1000, 0.25, float64(maxCPU)/1000) * 1000)
		}
		if mem == 0 {
			mem = int(ask(in, "Memory to share, in GB", float64(maxMem)/1024, 0.25, float64(maxMem)/1024) * 1024)
		}
	}
	if cpu == 0 {
		cpu = maxCPU
	}
	if mem == 0 {
		mem = maxMem
	}
	return cpu, mem
}

// builderTools checks what a builder builds with: Docker, Railpack, and the
// BuildKit container Railpack builds on, started here when it is missing. It
// returns Railpack's path.
func builderTools() string {
	if _, err := exec.LookPath("docker"); err != nil {
		die("docker is not installed: a builder builds with Docker (dnf install docker, or apt install docker.io; then systemctl enable --now docker)")
	}
	if out, err := exec.Command("docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		die("docker is not running: %s", strings.TrimSpace(string(out)))
	}
	railpack, err := exec.LookPath("railpack")
	if err != nil {
		die("railpack is not installed: it builds apps that have no Dockerfile (see https://railpack.com)")
	}
	// ARM builds (the agent's builder.go): QEMU, registered before BuildKit
	// starts. Without it, apps built here run on x86 machines only.
	fmt.Println("setting up ARM emulation (QEMU), so apps built here run on Macs and ARM servers too…")
	if out, err := exec.Command("docker", "run", "--rm", "--privileged", binfmtImage, "--install", "arm64").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: no ARM emulation, so apps built here run on x86 machines only: %v: %s\n", err, strings.TrimSpace(string(out)))
	}
	running, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", "buildkit").Output()
	var out []byte
	switch {
	case err != nil:
		fmt.Println("starting BuildKit (" + buildkitImage + ") for Railpack…")
		out, err = exec.Command("docker", "run", "-d", "--name", "buildkit", "--privileged", "--restart", "unless-stopped", buildkitImage).CombinedOutput()
	case strings.TrimSpace(string(running)) != "true":
		out, err = exec.Command("docker", "start", "buildkit").CombinedOutput()
	}
	if err != nil {
		die("start BuildKit: %v: %s", err, out)
	}
	return railpack
}

// ask reads a number from lo to hi; an empty answer takes def.
func ask(in *bufio.Reader, q string, def, lo, hi float64) float64 {
	r2 := func(x float64) float64 { return math.Floor(x*100) / 100 }
	for {
		fmt.Printf("%s [%g]: ", q, r2(def))
		line, err := in.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			return def
		}
		if v, perr := strconv.ParseFloat(line, 64); perr == nil && v >= lo && v <= hi {
			return v
		}
		fmt.Printf("  enter a number from %g to %g\n", lo, r2(hi))
		if err != nil {
			return def
		}
	}
}

func download(url, dst string) error {
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New(resp.Status)
	}
	tmp := dst + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		return err
	}
	f.Close()
	return os.Rename(tmp, dst)
}

func memTotalMB() int {
	b, _ := os.ReadFile("/proc/meminfo")
	var kb int
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fmt.Sscanf(strings.TrimPrefix(line, "MemTotal:"), "%d", &kb)
		}
	}
	return kb / 1024
}

func status() {
	st, err := local("GET", "/local/status", nil)
	if err != nil {
		die("%v", err)
	}
	sync := "never"
	if t, ok := st["last_sync_ok"].(float64); ok && t > 0 {
		sync = time.Since(time.UnixMilli(int64(t))).Round(time.Second).String() + " ago"
	}
	fmt.Printf("machine   %v (%v)\npaused    %v\nlast sync %s\nsharing   %v mCPU, %v MB (at most %v mCPU, %v MB)\n",
		st["machine_id"], st["name"], st["paused"], sync, st["offer_cpu_milli"], st["offer_mem_mb"], st["max_cpu_milli"], st["max_mem_mb"])
	agentVersion, _ := st["version"].(string)
	if agentVersion == "" {
		agentVersion = "older than v0.1.0" // agents before versions say none
	}
	fmt.Printf("version   agent %s, meshly %s\n", agentVersion, version.String())
	if exists(filepath.Join(stateDir, autoUpdateOffFile)) {
		fmt.Println("updates   by hand: sudo meshly update (sudo meshly autoupdate on: keep current by itself)")
	} else {
		fmt.Println("updates   by itself, within an hour of a release (sudo meshly autoupdate off to stop)")
	}
	if e, _ := st["runtime_error"].(string); e != "" {
		fmt.Println("runtime  ", e)
	}
	labs, _ := st["labs"].(map[string]any)
	switch {
	case labs == nil:
	case labs["share"] == true && labs["possible"] != true:
		fmt.Printf("labs      on, but this server can't run them: %v\n", labs["problem"])
	case labs["share"] == true:
		fmt.Printf("labs      on: %v running, %v MB (meshly labs off to stop)\n", labs["running"], labs["mem_mb"])
		if line := labsDiskLine(labs); line != "" {
			fmt.Println("labs disk", line)
		}
		if line := labsDownloadsLine(labs); line != "" {
			fmt.Println("downloads", line)
		}
	case labs["possible"] == true:
		fmt.Println("labs      off (meshly labs on: run Edorax learners' labs here instead of apps)")
	default:
		fmt.Println("labs      off")
	}
	if labs != nil && labs["share"] == true {
		switch problem, _ := labs["internet_problem"].(string); {
		case labs["internet"] == true && problem != "":
			fmt.Printf("internet  on for sandboxes, but this server can't give it: %s\n", problem)
		case labs["internet"] == true:
			fmt.Println("internet  on: agent sandboxes reach the websites they list through Meshly's gateway, never from your address (meshly labs internet off to stop)")
		case problem == "":
			fmt.Println("internet  off for sandboxes: you turned it off (meshly labs internet on: let them reach websites through Meshly's gateway)")
		default: // off, and it couldn't be on here: say why, rather than nothing
			fmt.Printf("internet  off for sandboxes, and this server can't give it yet: %s\n", problem)
		}
	}
	insts, _ := st["instances"].([]any)
	fmt.Printf("running   %d\n", len(insts))
	for _, x := range insts {
		i := x.(map[string]any)
		fmt.Printf("  %v  %v  %v  %v mCPU  %v MB\n", i["kind"], i["id"], i["state"], i["cpu_milli"], i["mem_mb"])
	}
}

func limits(args []string) {
	fs := flag.NewFlagSet("limits", flag.ExitOnError)
	cpu := fs.Int("cpu", 0, "CPU to share, in millicores")
	mem := fs.Int("mem", 0, "memory to share, in MB")
	fs.Parse(args)
	if _, err := local("POST", "/local/limits", map[string]int{"cpu_milli": *cpu, "mem_mb": *mem}); err != nil {
		die("%v", err)
	}
	fmt.Printf("now sharing %d mCPU and %d MB\n", *cpu, *mem)
}
