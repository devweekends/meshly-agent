//go:build linux

package agent

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Paths inside a VPS's disk, looked at from the machine (decision 0035). The
// agent runs as root on the machine, and the disk is the VPS's own: a symlink
// in it may point anywhere, such as the machine's /etc. Every path is
// therefore resolved by the kernel inside the disk (openat2), never by
// following links on the machine.

// cgroup2 says whether the machine's cgroups are version 2, which a VPS
// with systemd as its first program needs.
func cgroup2() bool {
	var st unix.Statfs_t
	return unix.Statfs("/sys/fs/cgroup", &st) == nil && st.Type == unix.CGROUP2_SUPER_MAGIC
}

// inDisk opens path, relative to the disk's root mnt, resolved by resolve.
func inDisk(mnt, path string, flags, resolve uint64) (int, error) {
	root, err := unix.Open(mnt, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(root)
	p := strings.Trim(path, "/")
	if p == "" {
		p = "."
	}
	return unix.Openat2(root, p, &unix.OpenHow{Flags: flags | unix.O_CLOEXEC, Resolve: resolve})
}

// diskFile says whether path is a regular file in the disk, as the VPS
// itself sees it (its symlinks followed inside the disk).
func diskFile(mnt, path string) bool {
	fd, err := inDisk(mnt, path, unix.O_PATH, unix.RESOLVE_IN_ROOT|unix.RESOLVE_NO_MAGICLINKS|unix.RESOLVE_NO_XDEV)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG
}

// diskDir makes sure path is a folder in the disk with no symlink anywhere on
// the way, making it and missing parents if need be, and gives its path on
// the machine for a bind mount. A symlink on the way is refused: the mount
// would follow it on the machine.
func diskDir(mnt, path string) (string, error) {
	const how = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		fd, err := inDisk(mnt, sub, unix.O_PATH|unix.O_DIRECTORY, how)
		if err == nil {
			unix.Close(fd)
			continue
		}
		if !errors.Is(err, unix.ENOENT) {
			return "", fmt.Errorf("/%s in its disk: %w", sub, err)
		}
		pfd, err := inDisk(mnt, strings.Join(parts[:i], "/"), unix.O_PATH|unix.O_DIRECTORY, how)
		if err != nil {
			return "", fmt.Errorf("/%s in its disk: %w", strings.Join(parts[:i], "/"), err)
		}
		err = unix.Mkdirat(pfd, parts[i], 0o755)
		unix.Close(pfd)
		if err != nil && !errors.Is(err, unix.EEXIST) {
			return "", fmt.Errorf("making /%s in its disk: %w", sub, err)
		}
	}
	return filepath.Join(mnt, filepath.FromSlash(strings.Trim(path, "/"))), nil
}

// diskMtab makes /etc/mtab in the disk a link to the list of mounts, as every
// Linux system has it, unless the disk has one already (incident 2026-12-11).
// The runtime makes it when an image has none (ubuntu:24.04 hasn't), but from
// the machine's side: through the idmapped mount of a VPS with user ids of its
// own, the machine's root is nobody, and making it fails with "value too large
// for defined data type". Made here, it belongs to the disk's root, like the
// image's files. A disk without a folder /etc of its own (none, or a symlink)
// is left alone.
func diskMtab(mnt string) error {
	const how = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV
	etc, err := inDisk(mnt, "etc", unix.O_PATH|unix.O_DIRECTORY, how)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return nil
	case err != nil:
		return fmt.Errorf("/etc in its disk: %w", err)
	}
	defer unix.Close(etc)
	if err := unix.Symlinkat("../proc/self/mounts", etc, "mtab"); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("making /etc/mtab in its disk: %w", err)
	}
	return nil
}
