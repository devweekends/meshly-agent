package agent

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Driver is the runtime driver: the only part of the agent that talks to the
// container engine. Podman implements it today; a micro-VM driver could later.
type Driver interface {
	List() ([]Container, error)
	Start(spec proto.InstanceSpec, hostPort int, lowPriority bool) error
	Logs(name string) string
	LogsSince(name string, after int64) ([]proto.LogLine, error)
	Remove(name string)
	Restart(name string) error // stop and start again, same container and port
	Stats(names []string) (map[string]ContainerStat, error)
}

// ContainerStat is one container's usage right now.
type ContainerStat struct {
	CPUPct float64 // share of one core: 100 = one full core
	MemMB  int
}

type Container struct {
	Name     string
	Instance string
	Kind     string
	State    string // running, exited, created, ...
	ExitCode int
	HostPort int
	Pid      int // its main process on this machine, while it runs (0: unknown)
}

// Podman drives a Docker-compatible CLI (podman by default; docker also works).
type Podman struct {
	Bin     string
	Machine string
	EnvDir  string // where each container's --env-file is written (mode 0600)
	// GuardApps keeps apps and jobs off the network around the machine (appguard.go).
	GuardApps bool

	mu       sync.Mutex
	authDir  string // this machine's login for the control plane's registry (builder.go)
	insecure bool   // that registry speaks plain HTTP (development)

	guardMu   sync.Mutex
	nft       string    // nftables' program; "" = nft
	appBridge string    // the apps' network's bridge, once known
	guardWhy  string    // why the guardrails aren't in place; "" = they are
	guardAt   time.Time // when they were last written
}

// setRegistry is where the login for the control plane's registry is; "" = none.
func (p *Podman) setRegistry(authDir string, insecure bool) {
	p.mu.Lock()
	p.authDir, p.insecure = authDir, insecure
	p.mu.Unlock()
}

func (p *Podman) run(args ...string) (string, error) {
	out, err := exec.Command(p.Bin, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// List returns the containers this agent created for this machine.
func (p *Podman) List() ([]Container, error) {
	out, err := p.run("ps", "-a", "--filter", "label=fyp.machine="+p.Machine, "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("%s ps: %v: %s", p.Bin, err, out)
	}
	var raw []struct {
		Names    []string
		State    string
		ExitCode int
		Pid      int
		Labels   map[string]string
	}
	if out != "" && out != "null" {
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			return nil, fmt.Errorf("parse ps: %v", err)
		}
	}
	cs := make([]Container, 0, len(raw))
	for _, c := range raw {
		name := ""
		if len(c.Names) > 0 {
			name = c.Names[0]
		}
		port, _ := strconv.Atoi(c.Labels["fyp.hostport"])
		cs = append(cs, Container{Name: name, Instance: c.Labels["fyp.instance"], Kind: c.Labels["fyp.kind"],
			State: c.State, ExitCode: c.ExitCode, HostPort: port, Pid: c.Pid})
	}
	return cs, nil
}

// Start creates and starts the instance's container with its CPU and memory
// limits. A service publishes its port on 127.0.0.1 only; Piko is the way in.
// On a shared laptop its network reaches the internet only (appguard.go).
//
// lowPriority (Meshly) protects the owner: the container gets the smallest CPU
// weight, so the owner's programs always win the CPU, and the highest OOM score,
// so if memory runs out the kernel kills our container before anything of the owner's.
func (p *Podman) Start(s proto.InstanceSpec, hostPort int, lowPriority bool) error {
	args := []string{"run", "-d", "--name", ContainerName(s.ID),
		"--label", "fyp.machine=" + p.Machine, "--label", "fyp.instance=" + s.ID, "--label", "fyp.kind=" + s.Kind,
		"--cpus", fmt.Sprintf("%.3f", float64(s.CPUMilli)/1000),
		"--memory", fmt.Sprintf("%dm", s.MemMB), "--memory-swap", fmt.Sprintf("%dm", s.MemMB),
		"--pids-limit", "256", "--security-opt", "no-new-privileges"}
	if lowPriority {
		args = append(args, "--cpu-shares", "2", "--oom-score-adj", "1000")
	}
	if n := p.guardedNetwork(); n != "" {
		args = append(args, "--network", n)
	}
	if s.Kind == proto.KindService {
		args = append(args, "--label", "fyp.hostport="+strconv.Itoa(hostPort),
			"-p", fmt.Sprintf("127.0.0.1:%d:%d", hostPort, s.Port), "--restart", "on-failure:3")
	}
	if len(s.Env) > 0 {
		// A file, not -e KEY=value: values stay off the command line, where any
		// program on the machine could read them in the process list. Podman
		// copies it into the container when it creates it, so it goes at once.
		f, err := p.writeEnv(s.ID, s.Env)
		if err != nil {
			return fmt.Errorf("environment: %v", err)
		}
		defer os.Remove(f)
		args = append(args, "--env-file", f)
	}
	p.mu.Lock()
	auth, insecure := p.authDir, p.insecure
	p.mu.Unlock()
	if auth != "" { // apps built from source are pulled with this machine's login
		if isDocker(p.Bin) {
			args = append([]string{"--config", auth}, args...)
		} else {
			args = append(args, "--authfile", filepath.Join(auth, "auth.json"))
			if insecure {
				args = append(args, "--tls-verify=false")
			}
		}
	}
	args = append(args, s.Image)
	args = append(args, s.Cmd...)
	if out, err := p.run(args...); err != nil {
		return fmt.Errorf("%s", lastLines(out, 3))
	}
	return nil
}

// Logs returns the end of the container's output (stdout and stderr), capped at 16 KB.
func (p *Podman) Logs(name string) string {
	out, _ := p.run("logs", "--tail", "200", name)
	if len(out) > 16<<10 {
		out = out[len(out)-16<<10:]
	}
	return out
}

// What one sync carries of a copy's new lines: an app that writes more than this
// between two syncs loses the oldest of them, never the newest.
const (
	logBatchLines = 1000
	logBatchBytes = 128 << 10
	logLineBytes  = 4 << 10 // longer lines are cut
)

// LogsSince returns the lines the container wrote after `after` (Unix ns), oldest
// first. With after = 0 (a new copy, or the agent restarted) it starts from the
// container's last lines; the control plane drops any it already has.
func (p *Podman) LogsSince(name string, after int64) ([]proto.LogLine, error) {
	args := []string{"logs", "--timestamps", "--tail", strconv.Itoa(logBatchLines)}
	if after > 0 {
		args = append(args, "--since", time.Unix(0, after).UTC().Format(time.RFC3339Nano))
	}
	out, err := p.run(append(args, name)...)
	if err != nil {
		return nil, fmt.Errorf("%s logs: %v: %s", p.Bin, err, lastLines(out, 2))
	}
	lines := parseLogLines(out, after)
	return capLines(lines, after > 0 && strings.Count(out, "\n")+1 >= logBatchLines), nil
}

// parseLogLines reads `podman logs --timestamps`: each line starts with an RFC
// 3339 time and a space. A line without one continues the line before it. Lines
// at or before `after` were sent already (--since includes its own instant).
func parseLogLines(out string, after int64) []proto.LogLine {
	var lines []proto.LogLine
	for _, l := range strings.Split(out, "\n") {
		ts, text, _ := strings.Cut(l, " ")
		t, err := time.Parse(time.RFC3339Nano, ts)
		switch {
		case err == nil:
			lines = append(lines, proto.LogLine{At: t.UnixNano(), Text: text})
		case len(lines) > 0:
			lines = append(lines, proto.LogLine{At: lines[len(lines)-1].At, Text: l})
		default:
			continue
		}
		if s := &lines[len(lines)-1].Text; len(*s) > logLineBytes {
			*s = strings.ToValidUTF8((*s)[:logLineBytes], "") + " …"
		}
	}
	// stdout and stderr are read separately, so their lines can come out of order.
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].At < lines[j].At })
	i := 0
	for i < len(lines) && lines[i].At <= after {
		i++
	}
	return lines[i:]
}

// capLines keeps the newest lines within logBatchBytes, and says so in a line of
// its own when older ones were left out (or podman had more than --tail gave).
func capLines(lines []proto.LogLine, more bool) []proto.LogLine {
	size, i := 0, len(lines)
	for i > 0 && size+len(lines[i-1].Text) <= logBatchBytes {
		i--
		size += len(lines[i].Text)
	}
	if i == 0 && !more {
		return lines
	}
	kept := lines[i:]
	if len(kept) == 0 {
		return kept
	}
	note := proto.LogLine{At: kept[0].At, Text: "[community cloud] earlier lines were skipped: the app wrote faster than its logs are sent"}
	return append([]proto.LogLine{note}, kept...)
}

// Restart stops a container (2 s to finish what it is doing) and starts it
// again. It keeps its name, its port and its environment.
func (p *Podman) Restart(name string) error {
	if out, err := p.run("restart", "-t", "2", name); err != nil {
		return fmt.Errorf("%s restart: %v: %s", p.Bin, err, lastLines(out, 2))
	}
	return nil
}

func (p *Podman) Remove(name string) {
	p.run("rm", "-f", "-t", "2", name)
	if p.EnvDir != "" {
		os.Remove(filepath.Join(p.EnvDir, strings.TrimPrefix(name, "fyp-")+".env"))
	}
}

// writeEnv writes the instance's environment as KEY=value lines, readable only by root.
func (p *Podman) writeEnv(id string, env map[string]string) (string, error) {
	if p.EnvDir == "" {
		return "", fmt.Errorf("no folder for environment files")
	}
	if err := os.MkdirAll(p.EnvDir, 0o700); err != nil {
		return "", err
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + env[k] + "\n")
	}
	f := filepath.Join(p.EnvDir, id+".env")
	return f, os.WriteFile(f, []byte(b.String()), 0o600)
}

// Stats measures the named running containers once (podman stats takes about
// a second, sampling CPU over that time).
func (p *Podman) Stats(names []string) (map[string]ContainerStat, error) {
	out := map[string]ContainerStat{}
	if len(names) == 0 {
		return out, nil
	}
	raw, err := p.run(append([]string{"stats", "--no-stream", "--format", "json"}, names...)...)
	if err != nil {
		return out, fmt.Errorf("%s stats: %v: %s", p.Bin, err, lastLines(raw, 2))
	}
	var rows []struct {
		Name       string `json:"name"`
		CPUPercent string `json:"cpu_percent"` // "12.34%"
		MemUsage   string `json:"mem_usage"`   // "2.871MB / 134.2MB"
	}
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return out, fmt.Errorf("parse stats: %v", err)
	}
	for _, r := range rows {
		cpu, _ := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(r.CPUPercent), "%"), 64)
		used, _, _ := strings.Cut(r.MemUsage, "/")
		out[r.Name] = ContainerStat{CPUPct: cpu, MemMB: int(parseBytes(used)/1e6 + 0.5)}
	}
	return out, nil
}

// parseBytes reads sizes as podman prints them: "512B", "2.871MB", "1.2GB"
// (powers of 1000) or "2.7MiB" (powers of 1024).
func parseBytes(s string) float64 {
	s = strings.TrimSpace(s)
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i < 0 {
		i = len(s)
	}
	n, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0
	}
	mult := map[string]float64{"": 1, "b": 1, "kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
		"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40}[strings.ToLower(strings.TrimSpace(s[i:]))]
	return n * mult
}

func ContainerName(instanceID string) string { return "fyp-" + instanceID }

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
