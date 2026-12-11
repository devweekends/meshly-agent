//go:build !darwin

package main

// handOff: on Windows and Linux the app serves in the process that started.
func handOff() bool { return false }
