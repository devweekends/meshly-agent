//go:build !linux

package agent

import "errors"

// VPSs run only on Linux machines (indisk_linux.go).

func cgroup2() bool                            { return false }
func diskFile(mnt, path string) bool           { return false }
func diskDir(mnt, path string) (string, error) { return "", errors.New("VPS disks need Linux") }
func diskMtab(mnt string) error                { return nil }
