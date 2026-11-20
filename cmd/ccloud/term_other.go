//go:build !linux && !darwin && !windows

package main

// noEcho can't hide typing here: the password shows.
func noEcho() (restore func()) { return func() {} }
