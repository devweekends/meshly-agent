//go:build !windows && !darwin

package main

import "errors"

// Meshly's desktop app runs on Windows and Macs; elsewhere (tests, a Linux
// build for development) it never replaces itself.

func canReplaceSelf() error             { return errors.New("Meshly updates itself on Windows and Macs only") }
func applyUpdate(s *stagedUpdate) error { return canReplaceSelf() }
func waitForOldMeshly()                 {}
func cleanAfterUpdate()                 {}

func agentOutdated() bool       { return false }
func stopAgentForUpdate() error { return canReplaceSelf() }
