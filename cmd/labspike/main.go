//go:build linux

// labspike boots lab microVMs with Firecracker and measures what hosted labs
// need: a cold boot to a ready guest agent, checks (exec), a terminal (pty), a
// snapshot, and copies restored from it (time, memory, isolation). Run it as
// root on a Linux machine with KVM, for example the Lima VM cc-kvm:
//
//	sudo labspike -firecracker FC -kernel vmlinux -rootfs rootfs.ext4 -guest labguest
//
// A spike for the lab design, not a product: the agent's lab manager will
// use internal/microvm and the control plane's pkg/labguest the same way.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devweekends/meshly-agent/internal/microvm"
	"github.com/devweekends/meshly-control-plane/pkg/labguest"
	"github.com/devweekends/meshly-control-plane/pkg/proto"
	"github.com/devweekends/meshly-control-plane/pkg/tunnel"
	"github.com/devweekends/meshly-control-plane/pkg/vpsdisk"
)

var (
	fcBin    = flag.String("firecracker", "", "the firecracker binary (or cloud-hypervisor's, with -vmm cloud-hypervisor)")
	vmmName  = flag.String("vmm", "firecracker", "what runs the machines: firecracker or cloud-hypervisor")
	kernel   = flag.String("kernel", "", "an uncompressed guest kernel (vmlinux)")
	rootfs   = flag.String("rootfs", "", "an ext4 root filesystem with systemd and bash")
	guestBin = flag.String("guest", "", "the labguest binary, built for this CPU")
	clones   = flag.Int("clones", 3, "copies to restore from the snapshot")
	memMiB   = flag.Int("mem", 512, "memory per machine, MiB")
	vcpus    = flag.Int("vcpus", 2, "vCPUs per machine")
	stateDir = flag.String("state", "/var/lib/labspike", "disks and snapshots (an XFS store with reflinks is made here)")
	runDir   = flag.String("run", "/run/labspike", "machine folders: sockets and console logs")
	bootArgs = flag.String("boot-args", "console=ttyS0 reboot=k panic=1 quiet loglevel=1 systemd.show_status=false", "kernel command line")
)

type result struct{ what, value string }

var results []result

func note(what, format string, args ...any) {
	v := fmt.Sprintf(format, args...)
	results = append(results, result{what, v})
	log.Printf("%-42s %s", what, v)
}

func ms(d time.Duration) string { return fmt.Sprintf("%d ms", d.Milliseconds()) }

func main() {
	flag.Parse()
	log.SetFlags(0)
	if os.Geteuid() != 0 {
		log.Fatal("labspike: run as root (KVM, loop mounts, the disk store)")
	}
	for name, v := range map[string]string{"firecracker": *fcBin, "kernel": *kernel, "rootfs": *rootfs, "guest": *guestBin} {
		if v == "" {
			log.Fatalf("labspike: -%s is needed", name)
		}
	}
	ctx := context.Background()
	os.RemoveAll(*runDir)
	must(os.MkdirAll(*runDir, 0o755))

	store, err := vpsdisk.OpenStore(*stateDir, 20)
	must(err)
	where := "the machine's own disk"
	if store.Image != "" {
		where = "an XFS image"
	}
	note("disk store", "%s, on %s", store.Dir, where)

	// 1. The lab template: the root filesystem with the guest agent in it.
	t := time.Now()
	template := filepath.Join(store.Dir, "template.ext4")
	os.Remove(template)
	run("cp", "--sparse=always", *rootfs, template)
	mnt := filepath.Join(*runDir, "mnt")
	must(os.MkdirAll(mnt, 0o755))
	must(vpsdisk.MountImage(template, mnt))
	must(installGuest(mnt, *guestBin))
	must(vpsdisk.Unmount(mnt))
	note("template (copy and install the agent)", "%s", ms(time.Since(t)))

	// 2. A cold boot.
	base := machineDir("base")
	baseDisk := filepath.Join(store.Dir, "base.ext4")
	t = time.Now()
	must(cloneDisk(template, baseDisk, base))
	note("disk copy (reflink)", "%s", ms(time.Since(t)))
	t = time.Now()
	m, err := microvm.Boot(ctx, microvm.Config{
		VMM: vmm(), Firecracker: *fcBin, Dir: base, Kernel: *kernel, BootArgs: *bootArgs,
		VCPUs: *vcpus, MemMiB: *memMiB, GuestCID: 3,
	})
	must(err)
	pong, err := waitReady(ctx, m, 90*time.Second)
	must(err)
	note("cold boot to a ready guest agent", "%s (guest uptime %.2f s)", ms(time.Since(t)), pong.Uptime)

	// 3. Checks. A ping first, to tell the connection's cost from the script's.
	var pings time.Duration
	for i := 0; i < 10; i++ {
		t = time.Now()
		conn, err := m.DialVsock(ctx, labguest.Port)
		must(err)
		_, err = labguest.Ping(conn)
		conn.Close()
		must(err)
		pings += time.Since(t)
	}
	note("vsock connect and ping (average of 10)", "%s", ms(pings/10))
	r := execIn(ctx, m, labguest.Request{Script: "systemctl is-system-running --wait; cut -d' ' -f1 /proc/uptime", Timeout: 60})
	note("boot settled (systemd done), guest uptime", "%s", strings.Join(strings.Fields(r.Output), ", "))
	var total time.Duration
	for i := 0; i < 5; i++ {
		t = time.Now()
		r := execIn(ctx, m, labguest.Request{Script: "true"})
		total += time.Since(t)
		if r.ExitCode != 0 {
			log.Fatalf("labspike: exec true: %+v", r)
		}
	}
	note("exec round trip (true, average of 5)", "%s", ms(total/5))
	r = execIn(ctx, m, labguest.Request{Script: "echo out; echo err >&2; exit 3"})
	note("exec exit code and output", "%d, %q", r.ExitCode, r.Output)
	r = execIn(ctx, m, labguest.Request{Script: "sleep 30", Timeout: 1})
	note("exec time limit (sleep 30, limit 1 s)", "timed_out=%v exit=%d after %d ms", r.TimedOut, r.ExitCode, r.DurationMS)
	r = execIn(ctx, m, labguest.Request{Script: "sleep 30 & echo started"})
	note("exec that leaves a program running", "exit=%d %q after %d ms", r.ExitCode, strings.TrimSpace(r.Output), r.DurationMS)
	r = execIn(ctx, m, labguest.Request{Script: `echo "$(id -un) $(uname -r) $(nproc) CPUs $(free -m | awk '/Mem:/{print $2}') MB"`})
	note("inside the guest", "%s", strings.TrimSpace(r.Output))

	// 4. A terminal.
	t = time.Now()
	code, seen, err := terminal(ctx, m)
	must(err)
	note("terminal: login shell, command, resize, exit", "%s, exit code %d, saw %q", ms(time.Since(t)), code, seen)

	// 5. A snapshot.
	snap, mem := filepath.Join(store.Dir, "base.snap"), filepath.Join(store.Dir, "base.mem")
	t = time.Now()
	must(m.Pause(ctx))
	must(m.Snapshot(ctx, snap, mem))
	note("pause and full snapshot", "%s", ms(time.Since(t)))
	note("snapshot files", "state %s, memory %s (%s on disk)", size(snap, false), size(mem, false), size(mem, true))
	must(m.Stop())

	// 6. Copies restored from the snapshot, all running at once.
	before := memAvailable()
	var copies []*microvm.Machine
	var pongs []labguest.Pong
	for i := 0; i < *clones; i++ {
		dir := machineDir(fmt.Sprintf("copy-%d", i))
		t = time.Now()
		must(cloneDisk(baseDisk, filepath.Join(store.Dir, fmt.Sprintf("copy-%d.ext4", i)), dir))
		cloned := time.Since(t)
		t = time.Now()
		c, err := microvm.Restore(ctx, microvm.Config{VMM: vmm(), Firecracker: *fcBin, Dir: dir}, snap, mem)
		must(err)
		loaded := time.Since(t)
		p, err := waitReady(ctx, c, 30*time.Second)
		must(err)
		note(fmt.Sprintf("copy %d: disk, restore, agent answers", i), "%s, %s, %s", ms(cloned), ms(loaded), ms(time.Since(t)))
		copies = append(copies, c)
		pongs = append(pongs, p)
	}
	var rss, pss int
	for i, c := range copies {
		r, p := smaps(c.PID())
		rss, pss = rss+r, pss+p
		note(fmt.Sprintf("copy %d memory (RSS, PSS)", i), "%d MB, %d MB", r>>10, p>>10)
	}
	note("all copies (RSS, PSS)", "%d MB, %d MB; host MemAvailable fell %d MB", rss>>10, pss>>10, (before-memAvailable())>>10)
	if len(copies) > 0 {
		var total time.Duration
		for i := 0; i < 5; i++ {
			t = time.Now()
			execIn(ctx, copies[0], labguest.Request{Script: "true"})
			total += time.Since(t)
		}
		note("exec round trip in a restored copy (average of 5)", "%s", ms(total/5))
	}
	if len(copies) >= 2 {
		execIn(ctx, copies[0], labguest.Request{Script: "echo mine > /root/mark"})
		r := execIn(ctx, copies[1], labguest.Request{Script: "cat /root/mark"})
		note("isolation: copy 1 reads copy 0's file", "exit %d (1 = not there, as it should be)", r.ExitCode)
		note("identity: copies share the boot id", "%v (each copy needs a fresh identity)", pongs[0].BootID == pongs[1].BootID)
	}
	for _, c := range copies {
		c.Stop()
	}

	fmt.Println("\nSummary")
	for _, r := range results {
		fmt.Printf("  %-42s %s\n", r.what, r.value)
	}
}

func machineDir(name string) string {
	dir := filepath.Join(*runDir, name)
	must(os.MkdirAll(dir, 0o755))
	return dir
}

// cloneDisk makes disk a reflink copy of src and links it into a machine's
// folder under the name the snapshot records.
func cloneDisk(src, disk, dir string) error {
	os.Remove(disk)
	if err := vpsdisk.Clone(src, disk); err != nil {
		return err
	}
	link := filepath.Join(dir, microvm.DiskName)
	os.Remove(link)
	return os.Symlink(disk, link)
}

const unit = `[Unit]
Description=Community Cloud lab guest agent
DefaultDependencies=no
After=local-fs.target

[Service]
ExecStart=/usr/local/bin/labguest
Restart=always
RestartSec=200ms

[Install]
WantedBy=sysinit.target
`

func installGuest(root, guest string) error {
	b, err := os.ReadFile(guest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "usr/local/bin/labguest"), b, 0o755); err != nil {
		return err
	}
	dir := filepath.Join(root, "etc/systemd/system")
	if err := os.WriteFile(filepath.Join(dir, "labguest.service"), []byte(unit), 0o644); err != nil {
		return err
	}
	wants := filepath.Join(dir, "sysinit.target.wants")
	if err := os.MkdirAll(wants, 0o755); err != nil {
		return err
	}
	os.Remove(filepath.Join(wants, "labguest.service"))
	return os.Symlink("/etc/systemd/system/labguest.service", filepath.Join(wants, "labguest.service"))
}

// waitReady dials the guest agent until it answers a ping.
func waitReady(ctx context.Context, m *microvm.Machine, limit time.Duration) (labguest.Pong, error) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		select {
		case <-m.Done():
			return labguest.Pong{}, fmt.Errorf("firecracker exited; see %s", filepath.Join(m.Dir, microvm.ConsoleLog))
		default:
		}
		try, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		conn, err := m.DialVsock(try, labguest.Port)
		if err == nil {
			conn.SetDeadline(time.Now().Add(time.Second))
			p, err := labguest.Ping(conn)
			conn.Close()
			cancel()
			if err == nil {
				return p, nil
			}
		} else {
			cancel()
		}
		time.Sleep(5 * time.Millisecond)
	}
	return labguest.Pong{}, fmt.Errorf("the guest agent did not answer within %s; see %s", limit, filepath.Join(m.Dir, microvm.ConsoleLog))
}

func execIn(ctx context.Context, m *microvm.Machine, req labguest.Request) labguest.ExecResult {
	conn, err := m.DialVsock(ctx, labguest.Port)
	must(err)
	defer conn.Close()
	r, err := labguest.Exec(conn, req)
	must(err)
	return r
}

// terminal opens a login shell, runs a command, resizes, and exits.
func terminal(ctx context.Context, m *microvm.Machine) (int, string, error) {
	conn, err := m.DialVsock(ctx, labguest.Port)
	if err != nil {
		return 0, "", err
	}
	defer conn.Close()
	if err := labguest.OpenPTY(conn, labguest.Request{Cols: 100, Rows: 30}); err != nil {
		return 0, "", err
	}
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	tunnel.WriteFrame(conn, proto.TermData, []byte("echo pty-$((6*7)); stty size\n"))
	var out strings.Builder
	sent := false
	for {
		typ, payload, err := tunnel.ReadFrame(conn)
		if err != nil {
			return 0, out.String(), fmt.Errorf("terminal: %w (output so far %q)", err, out.String())
		}
		switch typ {
		case proto.TermData:
			out.Write(payload)
			if !sent && strings.Contains(out.String(), "pty-42") && strings.Contains(out.String(), "30 100") {
				size, _ := json.Marshal(tunnel.Size{Cols: 120, Rows: 40})
				tunnel.WriteFrame(conn, proto.TermResize, size)
				tunnel.WriteFrame(conn, proto.TermData, []byte("stty size; exit 7\n"))
				sent = true
			}
		case proto.TermExit:
			var e struct{ Code int }
			json.Unmarshal(payload, &e)
			seen := "pty-42"
			if strings.Contains(out.String(), "40 120") {
				seen += ", size 30x100 then 40x120"
			}
			return e.Code, seen, nil
		}
	}
}

// smaps reads a process's resident and proportional memory, in kB.
func smaps(pid int) (rss, pss int) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.Atoi(fields[1])
		switch fields[0] {
		case "Rss:":
			rss = v
		case "Pss:":
			pss = v
		}
	}
	return rss, pss
}

func memAvailable() int {
	b, _ := os.ReadFile("/proc/meminfo")
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemAvailable:" {
			v, _ := strconv.Atoi(f[1])
			return v
		}
	}
	return 0
}

func size(path string, allocated bool) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "?"
	}
	n := fi.Size()
	if allocated {
		n = fi.Sys().(*syscall.Stat_t).Blocks * 512
	}
	return fmt.Sprintf("%d MB", n>>20)
}

func run(name string, args ...string) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		log.Fatalf("labspike: %s: %v: %s", name, err, out)
	}
}

func must(err error) {
	if err != nil {
		log.Fatalf("labspike: %v", err)
	}
}

// vmm is what -vmm names.
func vmm() microvm.VMM {
	if *vmmName == string(microvm.CloudHypervisor) {
		return microvm.CloudHypervisor
	}
	return microvm.Firecracker
}
