package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Signing in in the browser (decision 0034), as Claude Code does: the CLI asks
// the platform for a short code, opens the browser on the page that asks the
// person to allow it (or prints the address, for a computer with no screen,
// to open on a phone), and waits. What it asked for comes back once.

// defaultServer is the platform the CLI talks to when none is given or saved;
// a build for another platform sets it with -ldflags "-X main.defaultServer=…".
var defaultServer = "https://meshlycloud.com"

type deviceStart struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	Page       string `json:"verification_uri"`
	PageCode   string `json:"verification_uri_complete"`
	Interval   int    `json:"interval"`
	ExpiresIn  int    `json:"expires_in"`
}

// allowInBrowser asks for purpose (login or join, with what a join shares)
// and waits until the person allows it, denies it, or the code expires.
func allowInBrowser(server string, ask map[string]any) map[string]any {
	c := config{Server: server}
	var st deviceStart
	if err := call(c, "POST", "/api/v1/device/start", ask, &st); err != nil {
		die("could not start signing in: %v", err)
	}
	what := "sign in as you"
	if ask["purpose"] == "join" {
		what = "join this computer as yours"
	}
	opened := openBrowser(st.PageCode)
	fmt.Println()
	if opened {
		fmt.Println("Your browser is open. Check the code there and press Allow to " + what + ".")
		fmt.Println("Browser didn't open? Go to this address on any device:")
	} else {
		fmt.Println("To " + what + ", open this address on any device (a phone works):")
	}
	fmt.Printf("\n  %s\n\n", st.PageCode)
	fmt.Printf("and check that it shows the code \033[1m%s\033[0m.\n\n", st.UserCode)
	interval := time.Duration(max(st.Interval, 2)) * time.Second
	deadline := time.Now().Add(time.Duration(st.ExpiresIn) * time.Second)
	spin := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	for i := 0; time.Now().Before(deadline); i++ {
		fmt.Printf("\r%s waiting for you to allow it… (Ctrl+C to stop)", spin[i%len(spin)])
		time.Sleep(interval)
		var out map[string]any
		if err := call(c, "POST", "/api/v1/device/poll", map[string]string{"device_code": st.DeviceCode}, &out); err != nil {
			continue // a blip: ask again
		}
		switch out["status"] {
		case "allowed":
			fmt.Printf("\r\033[K✓ allowed as %v\n", out["email"])
			return out
		case "denied":
			fmt.Print("\r\033[K")
			die("it was denied in the browser")
		case "expired":
			fmt.Print("\r\033[K")
			die("the code expired: run the command again for a new one")
		}
	}
	fmt.Print("\r\033[K")
	die("nobody allowed it within %d minutes: run the command again", st.ExpiresIn/60)
	return nil
}

// openBrowser tries the computer's own way to open a web page. Under sudo it
// opens it as the person who ran sudo, in their desktop session, if there is
// one; on a server with no screen it simply fails, and the address is printed.
func openBrowser(url string) bool {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", url)
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("SUDO_USER") == "" {
			return false // no desktop to open it on
		}
		if _, err := exec.LookPath("xdg-open"); err != nil {
			return false
		}
		if u := os.Getenv("SUDO_USER"); u != "" && os.Geteuid() == 0 {
			env := desktopEnv(u)
			if env == nil {
				return false
			}
			c = exec.Command("runuser", append([]string{"-u", u, "--", "env"}, append(env, "xdg-open", url)...)...)
		} else {
			c = exec.Command("xdg-open", url)
		}
	}
	return c.Start() == nil
}

// desktopEnv finds the display of the person who ran sudo (sudo drops it), from
// one of their desktop session's programs. Nil when they have none.
func desktopEnv(user string) []string {
	out, err := exec.Command("pgrep", "-u", user, "-n", "-f", "gnome-session|cinnamon|xfce4-session|plasmashell|mate-session|lxsession|budgie|xdg-desktop-portal").Output()
	if err != nil {
		return nil
	}
	pid := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	b, err := os.ReadFile("/proc/" + pid + "/environ")
	if err != nil {
		return nil
	}
	var env []string
	for _, kv := range strings.Split(string(b), "\x00") {
		for _, k := range []string{"DISPLAY=", "WAYLAND_DISPLAY=", "XAUTHORITY=", "DBUS_SESSION_BUS_ADDRESS=", "XDG_RUNTIME_DIR="} {
			if strings.HasPrefix(kv, k) {
				env = append(env, kv)
			}
		}
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

func serverOr(flagValue, saved string) string {
	for _, s := range []string{flagValue, saved, defaultServer} {
		if s != "" {
			return strings.TrimSuffix(s, "/")
		}
	}
	return ""
}

// osName is shown on the page that allows a computer: "Linux Mint 22 (x86_64)".
func osName() string {
	name := runtime.GOOS
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
				name = strings.Trim(v, `"`)
			}
		}
	}
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	return fmt.Sprintf("%s (%s)", name, arch)
}
