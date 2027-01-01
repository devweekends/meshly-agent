package main

// meshly leave, and meshly leave --everything (meshly-control-plane decision
// 0077).
//
// leave stops sharing: the platform moves this server's apps, and the agent
// stops and won't start again. Everything else stays, so `meshly join` later
// starts from where it was.
//
// leave --everything takes Meshly off this server for good: it tells the
// platform the server left (so it is no longer listed anywhere), then
// deletes what the agent made here: the apps' and VPSs' containers, the
// images only they used, their networks, the lab machines and sandboxes, the
// VPSs' disks and their devices, the network pieces (meshly0, the labs'
// namespaces, the firewall tables), the state folder with the identity
// and every disk in it, the settings with the server key, the service, the
// agent, the saved login, and last this CLI. It lists what it found first
// and asks before it deletes. Programs it didn't install (Podman, WireGuard,
// Docker) stay, since other things may use them.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/devweekends/meshly-agent/internal/nbd"
)

// confirmWords is what the owner types to delete everything.
const confirmWords = "delete everything"

// A step of --everything: what it deletes, said before, and how.
type step struct {
	what string
	do   func() error
}

func leave(args []string) {
	fs := flag.NewFlagSet("leave", flag.ExitOnError)
	everything := fs.Bool("everything", false, "take Meshly off this server for good: tell the platform, delete its containers, disks, files and programs")
	yes := fs.Bool("yes", false, "with --everything: don't ask first (for scripts)")
	dryRun := fs.Bool("dry-run", false, "with --everything: only list what it would delete")
	fs.Parse(args)
	if !*everything {
		if *yes || *dryRun {
			die("--yes and --dry-run go with --everything")
		}
		leaveService()
		return
	}
	if os.Geteuid() != 0 && !*dryRun {
		die("leave --everything deletes system files: run it with sudo (or add --dry-run to only see the list)")
	}
	steps := planEverything()
	fmt.Println("meshly leave --everything will, in this order:")
	for i, s := range steps {
		fmt.Printf("  %2d. %s\n", i+1, s.what)
	}
	fmt.Println("Podman, WireGuard and Docker stay installed: other programs may use them.")
	if *dryRun {
		fmt.Println("(a dry run: nothing was changed)")
		return
	}
	if vps := vpsHere(); vps > 0 {
		fmt.Printf("\n%d VPS(s) run here. Their disks on this server are deleted too: the platform starts them on another\n", vps)
		fmt.Println("machine from their newest copy, if they have one. Wait for them to move first if you're not sure.")
	}
	if !*yes {
		if !interactive() {
			die("nothing was changed: add --yes to delete without asking")
		}
		fmt.Printf("\nThis can't be undone. Type %q to go on: ", confirmWords)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != confirmWords {
			die("nothing was changed")
		}
	}
	failed := 0
	for i, s := range steps {
		fmt.Printf("%2d. %s… ", i+1, s.what)
		if err := s.do(); err != nil {
			failed++
			fmt.Println("failed:", err)
			continue
		}
		fmt.Println("done")
	}
	if failed > 0 {
		die("%d step(s) failed (above). Run sudo meshly leave --everything again once you've fixed them: it does only what is left", failed)
	}
	fmt.Println("Meshly is gone from this server.")
}

// leaveService is plain leave: stop sharing, and keep everything else.
func leaveService() {
	if os.Geteuid() != 0 {
		die("leave removes a system service: run it with sudo")
	}
	local("POST", "/local/pause", nil) // say goodbye: the platform moves this server's apps at once
	time.Sleep(2 * time.Second)
	exec.Command("systemctl", "disable", "--now", serviceName).Run()
	os.Remove(unitFile)
	exec.Command("systemctl", "daemon-reload").Run()
	fmt.Println("left the pool: the agent is stopped and will not start again (its files stay in " + stateDir + ")")
	fmt.Println("to take everything off this server too: sudo meshly leave --everything")
}

// vpsHere counts the VPSs the agent says run here, 0 when it doesn't answer.
func vpsHere() int {
	st, err := local("GET", "/local/status", nil)
	if err != nil {
		return 0
	}
	n := 0
	insts, _ := st["instances"].([]any)
	for _, x := range insts {
		if i, ok := x.(map[string]any); ok && i["kind"] == "vps" {
			n++
		}
	}
	return n
}

// The places either layout, the agent's own default and the desktop app's
// agent keep things.
var (
	// /var/lib/meshly-agent is the desktop app's agent's, in a Windows
	// laptop's Ubuntu (packaging/agent).
	stateDirs = []string{newLayout.state, oldLayout.state, "/var/lib/fyp-agent", "/var/lib/meshly-agent"}
	wgKeyDir  = "/etc/wireguard/meshly" // the agent's VPS network keys (its vpsnet.go)
)

// planEverything lists what --everything does here: only what it found, so a
// dry run says what is really on this server, and a second run does only
// what the first left.
func planEverything() []step {
	var steps []step
	add := func(what string, do func() error) { steps = append(steps, step{what, do}) }

	server := strings.TrimSuffix(envValue(agentEnv, "CP"), "/")
	id := readIdentity()
	if server != "" && id.Token != "" {
		add("tell "+server+" that this server ("+id.MachineID+") left, so it is no longer listed", func() error {
			local("POST", "/local/pause", nil) // its apps move at once
			return tellLeft(server, id.Token)
		})
	}
	for _, l := range []layout{newLayout, oldLayout} {
		if exists(l.unit) {
			svc := l.service
			add("stop and remove the "+svc+" service", func() error {
				exec.Command("systemctl", "stop", autoUpdateUnit).Run()
				exec.Command("systemctl", "disable", "--now", svc).Run()
				return removeAll(l.unit)
			})
		}
	}
	var ours map[string]bool // this machine's VPSs: their networks and disks
	if has("podman") {
		ctrs, vps := ourContainers(id.MachineID)
		ours = vps
		if len(ctrs) > 0 {
			add(fmt.Sprintf("delete %d container(s): apps, VPSs and lab machines (%s)", len(ctrs), containerNames(ctrs)), func() error {
				var errs []string
				for _, c := range ctrs {
					if out, err := exec.Command("podman", "rm", "-f", "-t", "0", c.id).CombinedOutput(); err != nil {
						errs = append(errs, c.name+": "+strings.TrimSpace(string(out)))
					}
				}
				return joinErrs(errs)
			})
			var imgs []string
			for _, c := range ctrs {
				if c.image != "" {
					imgs = append(imgs, c.image)
				}
			}
			if imgs = uniq(imgs); len(imgs) > 0 {
				add(fmt.Sprintf("delete the %d image(s) those containers used, unless something else uses them", len(imgs)), func() error {
					for _, img := range imgs {
						exec.Command("podman", "rmi", img).Run() // in use by something else: it stays
					}
					return nil
				})
			}
		}
		if nets := ourNetworks(ours, id.MachineID); len(nets) > 0 {
			add(fmt.Sprintf("delete %d app or VPS network(s)", len(nets)), func() error {
				var errs []string
				for _, n := range nets {
					if out, err := exec.Command("podman", "network", "rm", "-f", n).CombinedOutput(); err != nil {
						errs = append(errs, n+": "+strings.TrimSpace(string(out)))
					}
				}
				return joinErrs(errs)
			})
		}
	}
	if has("docker") {
		if img, err := exec.Command("docker", "inspect", "-f", "{{.Config.Image}}", "buildkit").Output(); err == nil && strings.HasPrefix(strings.TrimSpace(string(img)), "moby/buildkit") {
			add("delete the builder's BuildKit container (docker: buildkit)", func() error {
				return run("docker", "rm", "-f", "buildkit")
			})
		}
	}
	// Disks come off in order: what is mounted from them, then their devices,
	// then the loop devices under the state folder.
	mnts := mountsUnder(stateDirs)
	if len(mnts) > 0 {
		add(fmt.Sprintf("unmount %d disk(s) mounted in the state folder", len(mnts)), func() error {
			var errs []string
			for _, m := range mnts {
				if out, err := exec.Command("umount", "-l", m).CombinedOutput(); err != nil {
					errs = append(errs, m+": "+strings.TrimSpace(string(out)))
				}
			}
			return joinErrs(errs)
		})
	}
	if devs := ourDisks(ours, mountSources(stateDirs)); len(devs) > 0 {
		add(fmt.Sprintf("let go of %d VPS or volume disk device(s) (/dev/nbd%s)", len(devs), joinInts(devs, ", /dev/nbd")), func() error {
			var errs []string
			for _, i := range devs {
				if err := nbd.Release(i); err != nil {
					errs = append(errs, fmt.Sprintf("nbd%d: %v", i, err))
				}
			}
			return joinErrs(errs)
		})
	}
	if loops := loopsUnder(stateDirs); len(loops) > 0 {
		add(fmt.Sprintf("detach %d loop device(s) (%s)", len(loops), strings.Join(loops, ", ")), func() error {
			var errs []string
			for _, l := range loops {
				if out, err := exec.Command("losetup", "-d", l).CombinedOutput(); err != nil {
					errs = append(errs, l+": "+strings.TrimSpace(string(out)))
				}
			}
			return joinErrs(errs)
		})
	}
	if nss := labNamespaces(); len(nss) > 0 {
		add(fmt.Sprintf("delete %d lab and sandbox network namespace(s)", len(nss)), func() error {
			var errs []string
			for _, ns := range nss {
				if out, err := exec.Command("ip", "netns", "del", ns).CombinedOutput(); err != nil {
					errs = append(errs, ns+": "+strings.TrimSpace(string(out)))
				}
			}
			return joinErrs(errs)
		})
	}
	if has("ip") && exec.Command("ip", "link", "show", "dev", "meshly0").Run() == nil {
		add("delete the VPS private network's interface (meshly0)", func() error {
			return run("ip", "link", "del", "dev", "meshly0")
		})
	}
	if tables := guardTables(id.MachineID); len(tables) > 0 {
		add("delete the firewall table(s) around apps and VPSs ("+strings.Join(tables, ", ")+")", func() error {
			var errs []string
			for _, t := range tables {
				if out, err := exec.Command("nft", "delete", "table", "inet", t).CombinedOutput(); err != nil {
					errs = append(errs, t+": "+strings.TrimSpace(string(out)))
				}
			}
			return joinErrs(errs)
		})
	}
	var files []string
	for _, p := range append(append([]string{}, stateDirs...),
		filepath.Dir(newLayout.env), filepath.Dir(oldLayout.env), wgKeyDir,
		newLayout.bin, newLayout.bin+".old", newLayout.bin+".update",
		oldLayout.bin, oldLayout.bin+".old") {
		if exists(p) {
			files = append(files, p)
		}
	}
	for _, p := range savedLogins() {
		files = append(files, p)
	}
	if len(files) > 0 {
		add("delete the files: "+strings.Join(files, ", "), func() error {
			var errs []string
			for _, p := range files {
				if err := removeAll(p); err != nil {
					errs = append(errs, err.Error())
				}
			}
			exec.Command("systemctl", "daemon-reload").Run()
			return joinErrs(errs)
		})
	}
	if self, err := os.Executable(); err == nil {
		if self, err = filepath.EvalSymlinks(self); err == nil {
			add("delete this meshly CLI ("+self+")", func() error {
				os.Remove(self + ".old")
				os.Remove(self + ".update")
				return removeAll(self) // it keeps running until it ends
			})
		}
	}
	return steps
}

// readIdentity reads the agent's identity: its machine and the token it
// talks to the platform with.
func readIdentity() (id struct {
	MachineID string `json:"machine_id"`
	Token     string `json:"token"`
}) {
	for _, d := range stateDirs {
		if b, err := os.ReadFile(filepath.Join(d, "identity.json")); err == nil && json.Unmarshal(b, &id) == nil && id.Token != "" {
			return id
		}
	}
	return id
}

// tellLeft tells the platform this server left for good: it takes the
// server out of its pool and off every list, as an admin removing it would.
func tellLeft(server, token string) error {
	req, _ := http.NewRequest(http.MethodPost, server+"/agent/v1/leave", bytes.NewReader([]byte("{}")))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("%v: ask the platform's admin to remove this server", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return nil // the platform no longer knows this server: it is gone already
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return fmt.Errorf("%s is older and can't be told: ask its admin to remove this server", server)
	default:
		return fmt.Errorf("%s answered %s: ask its admin to remove this server", server, resp.Status)
	}
}

func podmanOut(args ...string) string {
	out, _ := exec.Command("podman", args...).Output()
	return string(out)
}

func podmanLines(args ...string) []string {
	out, err := exec.Command("podman", args...).Output()
	if err != nil {
		return nil
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// A container of the agent's.
type container struct{ id, name, image string }

// ourContainers finds this machine's containers: its apps (fyp.machine) and
// VPSs (fyp.vpsmachine), and the short-lived ones it makes (fyp-vpsprep-,
// fyp-vpsseed-, fyp-labbake-) and its lab machines (cc.labs=1) when they use
// its state folder. Another agent's on the same computer stays. It also says
// which VPSs are this machine's.
func ourContainers(machine string) ([]container, map[string]bool) {
	vps := map[string]bool{}
	var out []container
	seen := map[string]bool{}
	take := func(id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		// name|image|vps label|app machine|vps machine|mount sources
		line := strings.TrimSpace(podmanOut("container", "inspect", "--format",
			`{{.Name}}|{{.Image}}|{{index .Config.Labels "fyp.vps"}}|{{index .Config.Labels "fyp.machine"}}|{{index .Config.Labels "fyp.vpsmachine"}}|{{range .Mounts}}{{.Source}},{{end}}`, id))
		f := strings.SplitN(line, "|", 6)
		if len(f) < 6 {
			return
		}
		name, image, vpsID, appM, vpsM := strings.TrimPrefix(f[0], "/"), f[1], f[2], f[3], f[4]
		mine := false
		switch {
		case appM != "" || vpsM != "":
			mine = machine == "" || appM == machine || vpsM == machine
		default: // no machine label: the agent's if it uses this machine's folders
			for _, src := range strings.Split(f[5], ",") {
				if src != "" && under(src, stateDirs) {
					mine = true
				}
			}
		}
		if !mine {
			return
		}
		if vpsID != "" {
			vps[vpsID] = true
		}
		out = append(out, container{id, name, image})
	}
	for _, filter := range []string{"name=^fyp-", "label=cc.labs=1"} {
		for _, id := range podmanLines("ps", "-a", "--filter", filter, "--format", "{{.ID}}") {
			take(id)
		}
	}
	return out, vps
}

// ourNetworks are this machine's VPSs' networks (fyp-vpsnet-ID), its apps'
// (meshly-apps-MACHINE, the agent's appguard.go), and the ones no container
// uses any more (left by VPSs, or an agent, that are gone).
func ourNetworks(ours map[string]bool, machine string) []string {
	var nets []string
	for _, n := range podmanLines("network", "ls", "--format", "{{.Name}}") {
		id, vps := strings.CutPrefix(n, "fyp-vpsnet-")
		apps, isApps := strings.CutPrefix(n, "meshly-apps-")
		if !vps && !isApps {
			continue
		}
		if (vps && ours[id]) || (isApps && apps == machine) || len(podmanLines("ps", "-a", "--filter", "network="+n, "--format", "{{.ID}}")) == 0 {
			nets = append(nets, n)
		}
	}
	return nets
}

// ourDisks are the NBD devices of this machine's VPSs (meshly-vps:ID@…),
// and any agent disk mounted in its state folder.
func ourDisks(ours map[string]bool, mountedHere map[string]bool) []int {
	paths, _ := filepath.Glob("/sys/block/nbd*/backend")
	var out []int
	for _, p := range paths {
		i, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(filepath.Dir(p)), "nbd"))
		if err != nil {
			continue
		}
		b := nbd.BackendID(i)
		if !strings.HasPrefix(b, "meshly-") {
			continue
		}
		vps, _, _ := strings.Cut(strings.TrimPrefix(b, "meshly-vps:"), "@")
		if (strings.HasPrefix(b, "meshly-vps:") && ours[vps]) || mountedHere[fmt.Sprintf("/dev/nbd%d", i)] {
			out = append(out, i)
		}
	}
	sort.Ints(out)
	return out
}

// mountSources are the devices mounted in dirs.
func mountSources(dirs []string) map[string]bool {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		for k, x := range f {
			if x == "-" && len(f) > k+2 && len(f) > 4 && under(unescapeOctal(f[4]), dirs) {
				out[f[k+2]] = true
			}
		}
	}
	return out
}

// mountsUnder lists the mount points inside dirs, the deepest first.
func mountsUnder(dirs []string) []string {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	return mountsIn(string(b), dirs)
}

func mountsIn(mountinfo string, dirs []string) []string {
	var out []string
	for _, line := range strings.Split(mountinfo, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		mp := unescapeOctal(f[4])
		if under(mp, dirs) {
			out = append(out, mp)
		}
	}
	out = uniq(out)
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// loopsUnder lists the loop devices whose file is inside dirs.
func loopsUnder(dirs []string) []string {
	if !has("losetup") {
		return nil
	}
	out, err := exec.Command("losetup", "-n", "-l", "-O", "NAME,BACK-FILE").Output()
	if err != nil {
		return nil
	}
	var loops []string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && under(strings.TrimSuffix(f[1], " (deleted)"), dirs) {
			loops = append(loops, f[0])
		}
	}
	return loops
}

// labNamespaces are the labs', sandboxes' and template builds' network
// namespaces: all named cclab-… (the agent's labs.go and buildnet.go).
func labNamespaces() []string {
	if !has("ip") {
		return nil
	}
	out, err := exec.Command("ip", "netns", "list").Output()
	if err != nil {
		return nil
	}
	var nss []string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], "cclab-") {
			nss = append(nss, f[0])
		}
	}
	return nss
}

// guardTables are the agent's firewall tables around VPSs (meshly_vps_…, its
// vpsguard.go) and apps (meshly_apps_…, its appguard.go): this machine's, or
// every one when it doesn't know which it is.
func guardTables(machine string) []string {
	if !has("nft") {
		return nil
	}
	out, err := exec.Command("nft", "list", "tables").Output()
	if err != nil {
		return nil
	}
	return guardTablesIn(string(out), machine)
}

// guardTablesIn reads them from what nft list tables says.
func guardTablesIn(out, machine string) []string {
	var ts []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != "table" || f[1] != "inet" {
			continue
		}
		for _, prefix := range []string{"meshly_vps_", "meshly_apps_"} {
			want := prefix + regexp.MustCompile(`[^A-Za-z0-9_]`).ReplaceAllString(machine, "_")
			if len(want) > 64 {
				want = want[:64]
			}
			if f[2] == want || (machine == "" && strings.HasPrefix(f[2], prefix)) {
				ts = append(ts, f[2])
			}
		}
	}
	return ts
}

// savedLogins are meshly login's saved sessions: root's, and the person's
// who ran sudo.
func savedLogins() []string {
	var out []string
	homes := []string{"/root"}
	if u := os.Getenv("SUDO_USER"); u != "" && u != "root" {
		if b, err := exec.Command("getent", "passwd", u).Output(); err == nil {
			if f := strings.Split(strings.TrimSpace(string(b)), ":"); len(f) >= 6 {
				homes = append(homes, f[5])
			}
		}
	}
	for _, h := range homes {
		for _, name := range []string{"meshly", "ccloud"} {
			if p := filepath.Join(h, ".config", name); exists(p) {
				out = append(out, p)
			}
		}
	}
	return out
}

func under(p string, dirs []string) bool {
	p = filepath.Clean(p)
	for _, d := range dirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

// unescapeOctal reads mountinfo's \040-style escapes.
func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// removeAll deletes p, and says so when something is left.
func removeAll(p string) error {
	if err := os.RemoveAll(p); err != nil {
		return err
	}
	if exists(p) {
		return fmt.Errorf("%s is still there", p)
	}
	return nil
}

func run(name string, args ...string) error {
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func uniq(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// containerNames lists the first 5 names.
func containerNames(cs []container) string {
	var ns []string
	for _, c := range cs {
		ns = append(ns, c.name)
	}
	if len(ns) > 5 {
		return strings.Join(ns[:5], ", ") + fmt.Sprintf(" and %d more", len(ns)-5)
	}
	return strings.Join(ns, ", ")
}

func joinInts(xs []int, sep string) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, sep)
}

func joinErrs(errs []string) error {
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(errs, "; "))
}
