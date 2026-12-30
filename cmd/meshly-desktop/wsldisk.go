package main

import "strings"

// Which WSL distro the agent runs in, and where Windows keeps its files. Here,
// not in the Windows files, so the tests run on every system.

// pickDistro chooses among the installed distros, the default one first: the
// first Ubuntu, or else the first that isn't Docker's.
func pickDistro(names []string) string {
	first := ""
	for _, n := range names {
		low := strings.ToLower(n)
		switch {
		case n == "" || strings.HasPrefix(low, "docker-desktop"):
		case strings.Contains(low, "ubuntu"):
			return n
		case first == "":
			first = n
		}
	}
	return first
}

// distroFolder is a distro's folder as Windows' registry has it, without the
// \\?\ some have in front.
func distroFolder(basePath string) string {
	return strings.TrimPrefix(basePath, `\\?\`)
}
