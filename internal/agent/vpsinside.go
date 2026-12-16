package agent

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Inside a VPS, beyond how it boots (decision 0037):
//
//   - rescue mode (Spec.Rescue): none of its owner's programs start, so a
//     VPS that a change broke can be reached and fixed. Its container is
//     made again, in rescue mode or as usual, whenever that changes;
//   - the setup script (Spec.Setup): run once, as root, the first time it
//     starts after the script was set or changed, before its startup
//     command. It is put in place, and its state read, with the startup
//     command (configure, vpsboot.go);
//   - the metadata file: what the control plane says about it
//     (Spec.Metadata), as /run/meshly/metadata.json. The agent keeps it in a
//     folder of its own that the container mounts read-only, so the VPS
//     sees each change at once and can't alter it.

// rescueInit is a rescue-mode VPS's first program, under --init: it starts
// nothing, and waits until the VPS stops.
const rescueInit = `echo "rescue boot $(date 2>/dev/null)" >>/var/log/meshly-boot.log 2>/dev/null
trap 'exit 0' TERM INT
while :; do sleep 86400 & wait $!; done`

// setupUnit runs the setup script under systemd: at every boot before the
// startup command, where run-setup runs it only when it changed since it
// last ran.
const setupUnit = `# Written by Meshly (decision 0037): runs the setup script set on this VPS's
# page once, the first time it starts after the script was set or changed.
[Unit]
Description=The setup script set on this VPS's Meshly page
After=network-online.target
Wants=network-online.target
Before=meshly-startup.service
ConditionFileNotEmpty=/etc/meshly/setup.sh

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/etc/meshly/run-setup
TimeoutStartSec=infinity

[Install]
WantedBy=multi-user.target
`

// runSetup runs the setup script if it isn't the one that last ran to the
// end, one run at a time. Its output goes to /var/log/meshly-setup.log, its
// state to /var/lib/meshly/setup: "<sum> running", then "<sum> done <code>".
// A run cut short (the VPS stopped) runs again at the next start.
const runSetup = `#!/bin/sh
# Written by Meshly (decision 0037): runs the setup script set on this VPS's
# page, if it changed since it last ran. To run it again: delete
# /var/lib/meshly/setup, then run this.
s=/etc/meshly/setup.sh st=/var/lib/meshly/setup pidf=/run/meshly-setup.pid
[ -s "$s" ] || exit 0
mkdir -p /var/lib/meshly || exit 1
sum=$(sha256sum <"$s" | cut -c1-16) was= state=
[ -f "$st" ] && read -r was state code <"$st"
[ "$was" = "$sum" ] && [ "$state" = done ] && exit 0
if [ -s "$pidf" ] && kill -0 "$(cat "$pidf")" 2>/dev/null; then exit 0; fi
echo $$ >"$pidf"
echo "$sum running" >"$st"
log=/var/log/meshly-setup.log
echo "=== $(date 2>/dev/null): the setup script starts" >>$log
case "$(head -c2 "$s")" in
  '#!') chmod 755 "$s"; "$s" ;;
  *) if command -v bash >/dev/null 2>&1; then bash -l "$s"; else sh -l "$s"; fi ;;
esac </dev/null >>$log 2>&1
code=$?
echo "=== $(date 2>/dev/null): it finished, exit code $code" >>$log
echo "$sum done $code" >"$st"
rm -f "$pidf"
exit 0
`

// setupFunc, in a shell inside a VPS, prints the state of its setup script:
// none, waiting, running, or "done CODE".
const setupFunc = `setup() {
  [ -s /etc/meshly/setup.sh ] || { echo none; return; }
  sum=$(sha256sum </etc/meshly/setup.sh | cut -c1-16) was= st= code=
  [ -f /var/lib/meshly/setup ] && read -r was st code </var/lib/meshly/setup
  if [ "$was" = "$sum" ] && [ "$st" = done ]; then echo "done $code"
  elif [ "$was" = "$sum" ] && [ -s /run/meshly-setup.pid ] && kill -0 "$(cat /run/meshly-setup.pid)" 2>/dev/null; then echo running
  else echo waiting; fi
}
`

// setupCheck prints the state of a VPS's setup script ("setup-state ...").
const setupCheck = setupFunc + `echo "setup-state $(setup)"`

// setupInfo is what the agent last read about a VPS's setup script.
type setupInfo struct {
	state     string // proto.Setup*, "" with none
	exit      int
	checkedAt time.Time
}

// setupRecheck is how often a VPS whose setup script waits or runs is asked
// again how it goes.
const setupRecheck = 15 * time.Second

// parseSetup reads "setup-state ..." from what a shell inside a VPS printed.
func parseSetup(out string) (setupInfo, bool) {
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "setup-state ")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		switch {
		case len(f) == 0:
		case f[0] == "none":
			return setupInfo{}, true
		case f[0] == "done":
			code := 0
			if len(f) > 1 {
				code, _ = strconv.Atoi(f[1])
			}
			if code != 0 {
				return setupInfo{state: proto.SetupFailed, exit: code}, true
			}
			return setupInfo{state: proto.SetupDone}, true
		case f[0] == proto.SetupWaiting || f[0] == proto.SetupRunning:
			return setupInfo{state: f[0]}, true
		}
	}
	return setupInfo{}, false
}

// noteSetup keeps what a shell inside VPS id said about its setup script.
func (m *vpsManager) noteSetup(id, out string) {
	si, ok := parseSetup(out)
	if !ok {
		return
	}
	si.checkedAt = time.Now()
	m.mu.Lock()
	m.setup[id] = si
	m.mu.Unlock()
}

// checkSetup asks a running VPS how its setup script goes.
func (m *vpsManager) checkSetup(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, m.bin, "exec", vpsContainer(id), "/bin/sh", "-c", setupCheck).CombinedOutput()
	if err != nil {
		return fmt.Errorf("reading its setup script's state: %v %s", err, lastLines(strings.TrimSpace(string(out)), 1))
	}
	m.noteSetup(id, string(out))
	return nil
}

// setupDue says whether VPS id's setup script, last seen waiting or running,
// is due to be asked about again. Call with m.mu held.
func (m *vpsManager) setupDue(id string) bool {
	si := m.setup[id]
	return (si.state == proto.SetupWaiting || si.state == proto.SetupRunning) && time.Since(si.checkedAt) >= setupRecheck
}

// setupFile is /etc/meshly/setup.sh for a script ("" for none): the script
// as it is, with nothing of Meshly's added. Whether it changed is told by
// the file's checksum, so the file must never change unless the script did.
func setupFile(script string) string {
	script = strings.TrimSpace(strings.ReplaceAll(script, "\r\n", "\n"))
	if script == "" {
		return ""
	}
	return script + "\n"
}

// configKey is what configure put in place for VPS s: its startup command
// and its setup script. A change of either puts them in place again.
func configKey(s proto.VPSSpec) string { return s.Startup + "\x00" + s.Setup }

// metaDir is the folder VPS id's container mounts at /run/meshly, read-only.
func (m *vpsManager) metaDir(id string) string { return filepath.Join(m.dir, id, "meta") }

// writeMetadata puts what the control plane says about VPS s into its
// metadata file, when that changed: written aside, then renamed, so a
// program inside never reads half a file.
func (m *vpsManager) writeMetadata(s proto.VPSSpec) error {
	dir := m.metaDir(s.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if len(s.Metadata) == 0 {
		return nil
	}
	p := filepath.Join(dir, "metadata.json")
	body := append(append([]byte{}, s.Metadata...), '\n')
	if old, err := os.ReadFile(p); err == nil && bytes.Equal(old, body) {
		return nil
	}
	tmp := p + ".new"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// sizeKey is the CPU and memory VPS s's spec gives it, as applied (resize).
func sizeKey(s proto.VPSSpec) string { return fmt.Sprintf("%d/%d", s.CPUMilli, s.MemMB) }

// resize gives VPS s's container the CPU and memory its spec says (decision
// 0038). `podman update` changes the limits of a running container at once
// and keeps them across restarts; where the runtime can't, its container is
// made again (a restart). An agent that just started applies the size once
// to every VPS, which changes nothing when it is already so.
func (m *vpsManager) resize(s proto.VPSSpec, on bool) error {
	limits := []string{"--cpus", fmt.Sprintf("%.3f", float64(s.CPUMilli)/1000),
		"--memory", fmt.Sprintf("%dm", s.MemMB), "--memory-swap", fmt.Sprintf("%dm", s.MemMB), vpsContainer(s.ID)}
	// Podman 5 refuses to update a container made with --rootfs, as a VPS
	// is, because it has no health check ("healthcheck-timeout must be at
	// least 1 second"), unless told it has none. Runtimes without that flag
	// (older Podman, Docker) take the update without it.
	out, err := m.run(append([]string{"update", "--no-healthcheck"}, limits...)...)
	if err != nil && strings.Contains(strings.ToLower(out), "unknown flag") {
		out, err = m.run(append([]string{"update"}, limits...)...)
	}
	if err != nil {
		log.Printf("vps: %s: the runtime couldn't change its size in place (%s): making its container again", s.Name, lastLines(out, 1))
		return m.remake(s, on) // create notes the size
	}
	m.mu.Lock()
	m.sized[s.ID] = sizeKey(s)
	m.mu.Unlock()
	return nil
}

// remake makes VPS s's container again, as it is wanted now: rescue mode on
// or off. It is stopped first (its disk stays open), and started again if on
// (switched on, and its machine not paused).
func (m *vpsManager) remake(s proto.VPSSpec, on bool) error {
	name := vpsContainer(s.ID)
	m.run("unpause", name)
	if out, err := m.run("stop", "-t", vpsStopWait, name); err != nil && !strings.Contains(strings.ToLower(out), "no such") {
		return fmt.Errorf("stopping it: %s", lastLines(out, 2))
	}
	m.dropContainer(s.ID)
	if !on {
		if d, ok := m.disk(s.ID); ok {
			return m.closeDisk(s.ID, d) // as stop does: made again when it starts
		}
		return nil
	}
	return m.create(s)
}
