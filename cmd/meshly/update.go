package main

// meshly update (meshly-control-plane decision 0057): replaces this server's
// agent and the meshly CLI with the ones its control plane hands out, and
// restarts the agent. Its settings and identity stay as they are: this is
// what meshly join installs, without joining again. The old binaries stay
// next to the new ones as .old, and go back by themselves if the new agent
// doesn't answer. The lab tools change only with -labs: new ones make the
// server prepare each lab again, which takes long on a slow connection.
//
// meshly update --auto is what the agent runs by itself, in a unit of its
// own, when its control plane hands out a newer release (the agent's
// autoupdate.go, meshly-control-plane decision 0077). It updates the lab
// tools too when the server has them and the release's differ, and when the
// new agent doesn't answer it writes the release down in autoUpdateFailedFile,
// so the agent doesn't try it again every hour.
//
// meshly autoupdate on | off: whether the agent does that.

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/version"
)

// updateWait is how long the new agent has to answer on its local API.
const updateWait = 60 * time.Second

// The agent's files in the state folder and its update's unit (its
// autoupdate.go): the same names, here.
const (
	autoUpdateOffFile    = "no-auto-update"
	autoUpdateFailedFile = "auto-update-failed"
	autoUpdateUnit       = "meshly-auto-update"
)

// autoUpdateCmd: meshly autoupdate on | off.
func autoUpdateCmd(args []string) {
	if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
		die("usage: meshly autoupdate on | off")
	}
	if os.Geteuid() != 0 {
		die("run it with sudo: it changes what the agent does")
	}
	off := filepath.Join(stateDir, autoUpdateOffFile)
	if args[0] == "off" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			die("%v", err)
		}
		if err := os.WriteFile(off, []byte("turned off with meshly autoupdate off\n"), 0o644); err != nil {
			die("%v", err)
		}
		fmt.Println("automatic updates off: this server keeps its agent until you run sudo meshly update")
		return
	}
	os.Remove(off)
	os.Remove(filepath.Join(stateDir, autoUpdateFailedFile)) // a fresh start: try the newest again
	fmt.Println("automatic updates on: within an hour of a new release this server installs it by itself,")
	fmt.Println("waiting while lab sessions or sandboxes run here (a day at most)")
}

func update(args []string) {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	labs := fs.Bool("labs", false, "update the lab tools too: each lab is then prepared again the first time it runs here")
	auto := fs.Bool("auto", false, "what the agent runs by itself: the lab tools too when they changed, and a failed release written down")
	fs.Parse(args)
	if os.Geteuid() != 0 {
		die("run it with sudo: it replaces the agent and restarts it")
	}
	if _, err := os.Stat(unitFile); err != nil {
		die("no agent is installed on this server (sudo meshly join installs one). On a Windows or Mac laptop, download the Meshly app again instead")
	}
	server := strings.TrimSuffix(envValue(agentEnv, "CP"), "/")
	if server == "" {
		die("%s doesn't say which platform this server joined", agentEnv)
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		die("can't find this CLI's own file: %v", err)
	}

	fmt.Println("downloading the agent and the meshly CLI from", server+"…")
	newAgent, newCLI := agentBin+".update", self+".update"
	defer os.Remove(newAgent)
	defer os.Remove(newCLI)
	if err := download(server+"/download/agent-linux-"+runtime.GOARCH, newAgent); err != nil {
		die("download the agent: %v", err)
	}
	if err := download(server+"/download/meshly-linux-"+runtime.GOARCH, newCLI); err != nil {
		die("download the meshly CLI: %v", err)
	}
	agentWas, agentNow := binVersion(agentBin, "-version"), binVersion(newAgent, "-version")
	cliWas, cliNow := version.String(), strings.TrimPrefix(binVersion(newCLI, "version"), "meshly ")
	if agentNow == "" || cliNow == "" {
		die("what was downloaded doesn't run here (agent %q, CLI %q): nothing changed", agentNow, cliNow)
	}
	if *auto && labToolsHere() && labToolsChanged(server) {
		*labs = true
	}
	if agentWas == agentNow && cliWas == cliNow && !*labs {
		fmt.Println("already up to date: agent", agentNow+", meshly", cliNow)
		return
	}
	failed = func() {
		if *auto {
			os.WriteFile(filepath.Join(stateDir, autoUpdateFailedFile), []byte(agentNow+"\n"), 0o644)
		}
	}

	// The CLI first: it isn't running anything. Then the agent, and restart it.
	if err := swapIn(newCLI, self); err != nil {
		die("install the meshly CLI: %v", err)
	}
	if err := swapIn(newAgent, agentBin); err != nil {
		die("install the agent: %v", err)
	}
	if *labs {
		labTools(server)
	}
	fmt.Println("restarting the agent…")
	if out, err := exec.Command("systemctl", "restart", serviceName).CombinedOutput(); err != nil {
		rollBack(fmt.Sprintf("systemctl restart: %v: %s", err, strings.TrimSpace(string(out))))
	}
	got, ok := waitForAgent(updateWait)
	if !ok {
		rollBack(fmt.Sprintf("the new agent didn't answer within %s", updateWait))
	}
	os.Remove(filepath.Join(stateDir, autoUpdateFailedFile))
	fmt.Printf("updated: agent %s → %s, meshly %s → %s\n", orOld(agentWas), got, orOld(cliWas), cliNow)
	fmt.Println("the old ones are kept as", agentBin+".old and", self+".old")
}

// swapIn puts the file at from in place of to, keeping the one there as
// to.old. A running program keeps its old file open, so this is safe while
// it runs.
func swapIn(from, to string) error {
	if _, err := os.Stat(to); err == nil {
		if err := os.Rename(to, to+".old"); err != nil {
			return err
		}
	}
	if err := os.Chmod(from, 0o755); err != nil {
		return err
	}
	return os.Rename(from, to)
}

// failed writes down a release that didn't take (update --auto sets it).
var failed = func() {}

// rollBack puts the old agent back and restarts it, then stops with why.
func rollBack(why string) {
	failed()
	fmt.Fprintln(os.Stderr, "meshly:", why, "- putting the old agent back")
	if _, err := os.Stat(agentBin + ".old"); err == nil {
		os.Rename(agentBin+".old", agentBin)
		exec.Command("systemctl", "restart", serviceName).Run()
	}
	die("the update didn't take; see meshly logs for why")
}

// waitForAgent waits for the agent's local API to answer and says which
// release it is.
func waitForAgent(wait time.Duration) (string, bool) {
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if st, err := local("GET", "/local/status", nil); err == nil {
			v, _ := st["version"].(string)
			return orOld(v), true
		}
	}
	return "", false
}

// binVersion runs a program with arg and returns the first line it prints,
// or "" when it doesn't run or knows no such option (agents older than
// v0.1.0 have no -version).
func binVersion(path, arg string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, arg).Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line)
}

func orOld(v string) string {
	if v == "" {
		return "older than v0.1.0"
	}
	return v
}

// envValue reads KEY=value from an env file such as the agent's.
func envValue(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), key+"="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}
