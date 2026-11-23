package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// noEcho stops the console showing what is typed (a password), and returns
// what turns it back on. Not a console: nothing to do.
func noEcho() (restore func()) {
	h := windows.Handle(os.Stdin.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return func() {}
	}
	if windows.SetConsoleMode(h, mode&^windows.ENABLE_ECHO_INPUT) != nil {
		return func() {}
	}
	return func() { windows.SetConsoleMode(h, mode) }
}
