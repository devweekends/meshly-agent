package main

import "testing"

// The distro Meshly's agent runs in: the first Ubuntu, the default one first,
// else the first that isn't Docker's.
func TestPickDistro(t *testing.T) {
	for _, c := range []struct {
		names []string
		want  string
	}{
		{nil, ""},
		{[]string{"docker-desktop"}, ""},
		{[]string{"docker-desktop", "Debian"}, "Debian"},
		{[]string{"Debian", "Ubuntu-24.04", "Ubuntu"}, "Ubuntu-24.04"},
	} {
		if got := pickDistro(c.names); got != c.want {
			t.Errorf("%v: %q, want %q", c.names, got, c.want)
		}
	}
}

// Windows keeps some distros' folders with the \\?\ prefix, which the call
// that measures the disk does not need.
func TestDistroFolder(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\a\AppData\Local\wsl\{1}`: `C:\Users\a\AppData\Local\wsl\{1}`,
		`\\?\D:\wsl\ubuntu`:                `D:\wsl\ubuntu`,
		"":                                 "",
	} {
		if got := distroFolder(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
