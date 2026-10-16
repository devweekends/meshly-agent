package agent

import (
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"

	"fyp/internal/proto"
)

// Driver is the runtime driver: the only part of the agent that talks to the
// container engine. Podman implements it today; a micro-VM driver could later.
type Driver interface {
	List() ([]Container, error)
	Start(spec proto.InstanceSpec, hostPort int, lowPriority bool) error
	Logs(name string) string
	Remove(name string)
}

type Container struct {
	Name     string
	Instance string
	Kind     string
	State    string // running, exited, created, ...
	ExitCode int
	HostPort int
}

// Podman drives a Docker-compatible CLI (podman by default; docker also works).
type Podman struct {
	Bin     string
	Machine string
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
			State: c.State, ExitCode: c.ExitCode, HostPort: port})
	}
	return cs, nil
}

// Start creates and starts the instance's container with its CPU and memory
// limits. A service publishes its port on 127.0.0.1 only; Piko is the way in.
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
	if s.Kind == proto.KindService {
		args = append(args, "--label", "fyp.hostport="+strconv.Itoa(hostPort),
			"-p", fmt.Sprintf("127.0.0.1:%d:%d", hostPort, s.Port), "--restart", "on-failure:3")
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

func (p *Podman) Remove(name string) {
	p.run("rm", "-f", "-t", "2", name)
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
