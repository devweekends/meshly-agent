package agent

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// How a VPS boots (decision 0035). A VPS is meant to behave like a server of
// one's own: what its owner set to start at boot comes back by itself after a
// reboot, or after it restarts on another machine from its newest copy.
//
//   - systemd: where the machine runs Podman on cgroup v2 and the VPS's disk
//     has systemd, systemd is the container's first program (--systemd=always).
//     Services its owner enabled (systemctl enable) start at every boot. New
//     disks get systemd when they are made; an older disk gets it when its
//     owner asks (Spec.Systemd).
//   - basic: everywhere else, Meshly's own small init (meshlyInit) runs
//     /etc/rc.local, /etc/meshly/boot.d, cron and the startup command.
//
// Either way, the startup command its owner set on its page (Spec.Startup) is
// kept running: written into the disk as /etc/meshly/startup.sh after each
// start, run by the meshly-startup service or by Meshly's init, and started
// again whenever it stops. The steps that run inside the VPS go through
// `podman exec`, where the VPS's own view of its files applies; from the
// machine, the agent only makes the journal's folder (indisk_linux.go).

const (
	vpsBootLabel = "fyp.vpsboot"
	// vpsStopWait is how long (seconds) a VPS has to stop before it is
	// killed: systemd stops services one at a time, each within 20 s.
	vpsStopWait = "30"
	// prepTimeout bounds installing systemd: a slow mirror or link.
	prepTimeout = 10 * time.Minute
	// configureTimeout bounds the steps after a start, systemd's boot included.
	configureTimeout = 2 * time.Minute
	maxFailedUnits   = 10
)

// systemdPaths are where a disk's systemd may be (merged /usr or not).
var systemdPaths = []string{"/usr/lib/systemd/systemd", "/lib/systemd/systemd"}

// diskSystemd is the path of the systemd a disk has ("" for none), as the
// VPS sees it.
func diskSystemd(mnt string) string {
	for _, p := range systemdPaths {
		if diskFile(mnt, p) {
			return p
		}
	}
	return ""
}

// meshlyInit is a basic VPS's first program, under --init (catatonit). It
// clears the PID files a crash left (its /run is on its disk), runs what an
// old-style server runs at boot, starts cron when the disk has it, then waits
// until the VPS stops.
const meshlyInit = `log=/var/log/meshly-boot.log
echo "boot $(date 2>/dev/null)" >>$log 2>/dev/null
rm -f /run/*.pid /var/run/*.pid /run/crond.reboot /var/run/crond.reboot 2>/dev/null
[ -x /etc/rc.local ] && /etc/rc.local >>$log 2>&1
for f in /etc/meshly/boot.d/*; do [ -x "$f" ] && "$f" >>$log 2>&1; done
command -v cron >/dev/null 2>&1 && cron >>$log 2>&1
[ -x /etc/meshly/run-startup ] && /etc/meshly/run-startup >>$log 2>&1
trap 'exit 0' TERM INT
while :; do sleep 86400 & wait $!; done`

// installSystemd puts systemd into a disk, run in a one-off container on it
// (prepTimeout). Only Ubuntu and Debian disks: what Meshly's images are. The
// drop-ins keep the journal small and let services stop within vpsStopWait.
const installSystemd = `set -e
if ! command -v apt-get >/dev/null 2>&1; then
  echo "systemd can be turned on only for Ubuntu and Debian disks" >&2; exit 3
fi
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends systemd systemd-sysv dbus libpam-systemd cron >/dev/null
mkdir -p /etc/systemd/journald.conf.d /etc/systemd/system.conf.d /var/log/journal
printf '[Journal]\nSystemMaxUse=200M\nRuntimeMaxUse=32M\n' > /etc/systemd/journald.conf.d/meshly.conf
printf '[Manager]\nDefaultTimeoutStopSec=20s\n' > /etc/systemd/system.conf.d/meshly.conf
apt-get clean
echo "systemd installed"`

// startupUnit runs the startup command under systemd, again 3 s after it
// stops, for ever; with no command it doesn't run.
const startupUnit = `# Written by Meshly (decision 0035): runs the startup command set on this
# VPS's page. Change the command there; this file is written again on every start.
[Unit]
Description=The startup command set on this VPS's Meshly page
After=network-online.target meshly-setup.service
Wants=network-online.target
ConditionFileNotEmpty=/etc/meshly/startup.sh
StartLimitIntervalSec=0

[Service]
Type=simple
Environment=HOME=/root
WorkingDirectory=-/root
ExecStart=/bin/sh -c 'if command -v bash >/dev/null 2>&1; then exec bash -l /etc/meshly/startup.sh; else exec sh -l /etc/meshly/startup.sh; fi'
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`

// runStartup keeps the startup command running in a basic VPS: a loop in a
// session of its own, so running it again stops the old loop and what it
// started, then starts a new one. Its log is cut when it passes 10 MB.
const runStartup = `#!/bin/sh
# Written by Meshly (decision 0035): keeps the startup command set on this
# VPS's page running when it boots without systemd. Run it to restart it.
pidf=/run/meshly-startup.pid
if [ -s "$pidf" ]; then kill -TERM "-$(cat "$pidf")" 2>/dev/null; fi
rm -f "$pidf"
[ -s /etc/meshly/startup.sh ] || exit 0
setsid sh -c 'log=/var/log/meshly-startup.log
while :; do
  [ "$(wc -c <$log 2>/dev/null || echo 0)" -gt 10485760 ] && : >$log
  if command -v bash >/dev/null 2>&1; then bash -l /etc/meshly/startup.sh; else sh -l /etc/meshly/startup.sh; fi >>$log 2>&1
  sleep 3
done' </dev/null >/dev/null 2>&1 &
echo $! >"$pidf"
`

// configure puts the startup command and the setup script (decision 0037)
// in place inside a running VPS: the setup script runs if it hasn't, then
// the startup command starts again if it changed or isn't running.
// Arguments (base64; an empty file removes it): the command file, its unit,
// its helper, then the boot mode, then the setup script, its unit, its
// helper. Under systemd it first waits (60 s at most) for the boot to
// finish, then lists the services that failed ("failed-unit NAME"). Last it
// prints the setup script's state ("setup-state ...").
const configure = `d=/etc/meshly
mkdir -p "$d" || exit 1
put() { # file, base64 content ("" removes it); prints the file when it changed
  if [ -z "$2" ]; then if [ -e "$1" ]; then rm -f "$1" && echo "$1"; fi; return 0; fi
  printf %s "$2" | base64 -d >"$1.meshly-new" || return 1
  if cmp -s "$1.meshly-new" "$1"; then rm -f "$1.meshly-new"; else mv -f "$1.meshly-new" "$1" && echo "$1"; fi
}
` + setupFunc + `changed=$(put "$d/startup.sh" "$1") || exit 1
put "$d/run-startup" "$3" >/dev/null && chmod 755 "$d/run-startup" || exit 1
sc=$(put "$d/setup.sh" "$5") || exit 1
put "$d/run-setup" "$7" >/dev/null && chmod 755 "$d/run-setup" || exit 1
if [ "$4" = systemd ]; then
  # Meshly's drop-ins (installSystemd), back on a disk that lost them when it
  # was made (F-1 in the VPS move test of 2026-12-25): in force from its next
  # boot. Only in a VPS (/run/meshly is its metadata).
  if [ -d /run/meshly ]; then
    [ -e /etc/systemd/journald.conf.d/meshly.conf ] || { mkdir -p /etc/systemd/journald.conf.d &&
      printf '[Journal]\nSystemMaxUse=200M\nRuntimeMaxUse=32M\n' >/etc/systemd/journald.conf.d/meshly.conf; } 2>/dev/null
    [ -e /etc/systemd/system.conf.d/meshly.conf ] || { mkdir -p /etc/systemd/system.conf.d &&
      printf '[Manager]\nDefaultTimeoutStopSec=20s\n' >/etc/systemd/system.conf.d/meshly.conf; } 2>/dev/null
  fi
  i=0
  while [ $i -lt 60 ]; do
    case "$(systemctl is-system-running 2>/dev/null)" in running|degraded) break ;; esac
    sleep 1; i=$((i+1))
  done
  u=/etc/systemd/system/meshly-startup.service
  uc=$(put "$u" "$2") || exit 1
  suc=$(put /etc/systemd/system/meshly-setup.service "$6") || exit 1
  [ -n "$uc$suc" ] && systemctl daemon-reload
  for x in meshly-setup meshly-startup; do
    systemctl is-enabled -q $x.service 2>/dev/null || systemctl enable -q $x.service 2>/dev/null
  done
  if [ -s "$d/setup.sh" ]; then
    case "$(systemctl is-active meshly-setup.service 2>/dev/null)" in
      activating) ;;
      active) [ -n "$sc" ] && systemctl restart --no-block meshly-setup.service ;;
      *) systemctl start --no-block meshly-setup.service ;;
    esac
  fi
  if [ -s "$d/startup.sh" ]; then
    if [ -n "$changed$uc" ] || ! systemctl is-active -q meshly-startup.service; then systemctl restart --no-block meshly-startup.service; fi
  else
    systemctl stop --no-block meshly-startup.service 2>/dev/null
  fi
  systemctl --failed --plain --no-legend --no-pager 2>/dev/null | while read -r unit rest; do echo "failed-unit $unit"; done
else
  case "$(setup)" in
    waiting) setsid sh -c '/etc/meshly/run-setup; /etc/meshly/run-startup' </dev/null >/dev/null 2>&1 & ;;
    running) ;;
    *) if [ -n "$changed" ] || ! { [ -s /run/meshly-startup.pid ] && kill -0 "$(cat /run/meshly-startup.pid)" 2>/dev/null; }; then "$d/run-startup"; fi ;;
  esac
fi
echo "setup-state $(setup)"
exit 0`

// startupFile is /etc/meshly/startup.sh for a command ("" for none).
func startupFile(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	return "# The startup command set on this VPS's Meshly page (decision 0035).\n" +
		"# Meshly writes this file on every start: change the command on the page.\n" + cmd + "\n"
}

func b64(s string) string {
	if s == "" {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// bootMode is how VPS s starts from disk d: systemd when the disk has it and
// this machine can, basic otherwise. It also gives the systemd to run, and a
// note when the disk has systemd that this machine can't start.
func (m *vpsManager) bootMode(d vpsDisk) (mode, systemd, note string) {
	systemd = diskSystemd(d.mnt)
	switch {
	case systemd == "":
		return proto.BootBasic, "", ""
	case !m.systemdHost:
		return proto.BootBasic, "", "Its disk has systemd, but this machine can't start a VPS with it (it needs Podman on cgroup v2), " +
			"so Meshly's own init starts it: its startup command still runs."
	}
	return proto.BootSystemd, systemd, ""
}

// tmpSize is the size (MB) of a systemd VPS's /tmp, kept in its memory: a
// quarter of it, between 64 MB and 1 GB.
func tmpSize(memMB int) int {
	return min(max(memMB/4, 64), 1024)
}

// bootIDPath is the file a systemd VPS sees as its kernel's boot id: a new one
// at each start, so its journal tells its boots apart (they would all share
// the machine's).
func (m *vpsManager) bootIDPath(id string) string { return filepath.Join(m.dir, id, "boot_id") }

func (m *vpsManager) newBootID(id string) error {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	if err := os.MkdirAll(filepath.Dir(m.bootIDPath(id)), 0o700); err != nil {
		return err
	}
	return os.WriteFile(m.bootIDPath(id), []byte(fmt.Sprintf("%x-%x-%x-%x-%x\n", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])), 0o644)
}

// setNote keeps (or with "" clears) what its report says about how it boots.
func (m *vpsManager) setNote(id, note string) {
	m.mu.Lock()
	if note == "" {
		delete(m.notes, id)
	} else {
		m.notes[id] = note
	}
	m.mu.Unlock()
}

// usernsRefused says the runtime refused a container a user namespace of its
// own. root is the disk's mount point: the runtime opens it as the container's
// root, so a "permission denied" about it is the user namespace's too.
// "Value too large for defined data type" (EOVERFLOW) means a file the runtime
// made there could belong to no one in it (incident 2026-12-11). prepDisk
// prevents both; this keeps a machine where something else still stands in
// the way from failing its VPSs: they run without user ids of their own.
func usernsRefused(out, root string) bool {
	low := strings.ToLower(out)
	for _, w := range []string{"userns", "subuid", "subgid", "user namespace", "newuidmap", "idmap",
		"value too large for defined data type"} {
		if strings.Contains(low, w) {
			return true
		}
	}
	return root != "" && strings.Contains(low, "permission denied") && strings.Contains(out, root)
}

// prepDisk readies VPS disk d, mounted, for a container with user ids of its
// own (incident 2026-12-11), before the runtime makes or starts one on it.
// Neither step stops the VPS when it fails: the runtime then refuses the user
// namespace, and the VPS runs without one (usernsRefused).
//
//   - The disk gets /etc/mtab (diskMtab).
//   - Every folder on the way to its mount point lets others pass (0711, as
//     Podman's own storage): the runtime opens the disk as the container's
//     root, an unprivileged user on the machine.
//   - So what the agent keeps in its own folder stays private, the VPSs'
//     folder (metadata, host keys) is made 0700, as the store of disk images
//     is (ensureStore). The runtime reads what it bind-mounts as the machine's
//     root, so these needn't be passable.
func (m *vpsManager) prepDisk(name string, d vpsDisk) {
	if err := diskMtab(d.mnt); err != nil {
		log.Printf("vps: %s: %v", name, err)
	}
	if err := passable(m.stateDir, filepath.Dir(d.mnt)); err != nil {
		log.Printf("vps: %s: letting its container reach its disk: %v", name, err)
	}
	err := os.MkdirAll(m.dir, 0o700)
	if err == nil {
		err = os.Chmod(m.dir, 0o700)
	}
	if err != nil {
		log.Printf("vps: %s: making the VPSs' folder private: %v", name, err)
	}
}

// passable lets others pass through each folder (adds 0011), making it if missing.
func passable(dirs ...string) error {
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o711); err != nil {
			return err
		}
		st, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if mode := st.Mode().Perm(); mode&0o011 != 0o011 {
			if err := os.Chmod(dir, mode|0o011); err != nil {
				return err
			}
		}
	}
	return nil
}

// installSystemdInto puts systemd into VPS s's disk d, which is mounted and
// whose VPS doesn't run, from its system's own package mirror, in a one-off
// container on its own network.
func (m *vpsManager) installSystemdInto(s proto.VPSSpec, d vpsDisk) error {
	name := "fyp-vpsprep-" + s.ID
	m.prepDisk(s.Name, d)
	for try := 0; try < 2; try++ {
		m.run("rm", "-f", name) // a try an agent restart cut short
		m.mu.Lock()
		userns := !m.noUserns && !isDocker(m.bin)
		m.mu.Unlock()
		args := []string{"run", "--rm", "--name", name, "--label", "fyp.vpsprep=" + s.ID, "-e", vpsPath, "-e", "HOME=/root"}
		if n := m.network(s.ID); n != "" {
			args = append(args, "--network", n)
		}
		m.guard(m.guardIDs(s.ID)) // its network is fenced before anything runs on it
		root := d.mnt
		if userns {
			args = append(args, "--userns=auto:size=65536")
			root += ":idmap"
		}
		args = append(args, "--rootfs", root, "/bin/sh", "-c", installSystemd)
		ctx, cancel := context.WithTimeout(context.Background(), prepTimeout)
		out, err := exec.CommandContext(ctx, m.bin, args...).CombinedOutput()
		timedOut := ctx.Err() != nil
		cancel()
		switch {
		case timedOut:
			m.run("rm", "-f", name)
			return errors.New("it took longer than 10 minutes")
		case err != nil && userns && usernsRefused(string(out), d.mnt):
			m.mu.Lock()
			m.noUserns = true
			m.mu.Unlock()
			log.Printf("vps: no user namespaces for containers here (%s): VPSs run without one", lastLines(strings.TrimSpace(string(out)), 1))
			continue
		case err != nil:
			return fmt.Errorf("%s", lastLines(strings.TrimSpace(string(out)), 2))
		}
		if diskSystemd(d.mnt) == "" {
			return errors.New("the packages installed, but systemd isn't where it should be")
		}
		log.Printf("vps: %s: systemd installed in its disk", s.Name)
		return nil
	}
	return errors.New("the runtime refused the container that installs it")
}

// turnOnSystemd installs systemd in a VPS's disk that has none, its owner
// having asked, then makes its container again so that systemd starts it.
// It is stopped meanwhile and started again after (unless switched off).
// When systemd can't be installed it runs as before, and its report says why.
func (m *vpsManager) turnOnSystemd(s proto.VPSSpec) error {
	d, ok := m.disk(s.ID)
	if !ok || !exists(d.ready) {
		return errors.New("its disk isn't on this machine yet")
	}
	name := vpsContainer(s.ID)
	on := s.Power == proto.VPSOn
	m.run("unpause", name)
	if out, err := m.run("stop", "-t", vpsStopWait, name); err != nil && !strings.Contains(strings.ToLower(out), "no such") {
		return fmt.Errorf("stopping it: %s", lastLines(out, 2))
	}
	if err := m.openDisk(s, d); err != nil {
		return err
	}
	if diskSystemd(d.mnt) == "" {
		if err := m.installSystemdInto(s, d); err != nil {
			m.setNote(s.ID, "systemd couldn't be installed ("+err.Error()+"), so it runs as before.")
			if on {
				return m.start(s)
			}
			return nil
		}
	}
	m.setNote(s.ID, "")
	m.dropContainer(s.ID)
	if !on {
		return nil // made again, with systemd, when it is started
	}
	return m.create(s)
}

// afterStart runs the steps inside a VPS that just started: its startup
// command, and (with systemd) which services failed. It runs on its own, so a
// slow boot holds nothing up.
func (m *vpsManager) afterStart(s proto.VPSSpec, mode string) {
	if !m.bootSteps || mode == proto.BootRescue { // in rescue mode, nothing of its own runs (decision 0037)
		return
	}
	if err := m.configureVPS(s, mode); err != nil {
		log.Printf("vps: %s: %v", s.Name, err)
	}
	if m.notify != nil {
		m.notify()
	}
}

// configureVPS puts VPS s's startup command and setup script in place
// inside it (it runs, in mode), runs the setup script if it hasn't, starts
// the command again if it changed, and notes the services that failed and
// how the setup script goes.
func (m *vpsManager) configureVPS(s proto.VPSSpec, mode string) error {
	m.mu.Lock()
	m.startupDone[s.ID] = configKey(s) // claimed now, so a reconcile meanwhile doesn't do it too
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), configureTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, m.bin, "exec", vpsContainer(s.ID), "/bin/sh", "-c", configure, "sh",
		b64(startupFile(s.Startup)), b64(startupUnit), b64(runStartup), mode,
		b64(setupFile(s.Setup)), b64(setupUnit), b64(runSetup)).CombinedOutput()
	if err != nil {
		m.mu.Lock()
		delete(m.startupDone, s.ID) // tried again at the next reconcile
		m.mu.Unlock()
		return fmt.Errorf("putting its startup command in place: %v %s", err, lastLines(strings.TrimSpace(string(out)), 2))
	}
	var failed []string
	for _, line := range strings.Split(string(out), "\n") {
		if unit, ok := strings.CutPrefix(strings.TrimSpace(line), "failed-unit "); ok && unit != "" && len(failed) < maxFailedUnits {
			failed = append(failed, unit)
		}
	}
	m.mu.Lock()
	if len(failed) > 0 {
		m.failedUnits[s.ID] = failed
	} else {
		delete(m.failedUnits, s.ID)
	}
	m.mu.Unlock()
	m.noteSetup(s.ID, string(out))
	return nil
}
