//go:build linux || darwin

package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const deployDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// deployDirChmod sets the mode through the new directory's open descriptor.
var deployDirChmod = unix.Fchmod

func makeDeployDir(path string, mode os.FileMode) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	parent, err := unix.Open("/", deployDirFlags, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()
	if path == "/" {
		return nil
	}

	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for i, part := range parts {
		current := filepath.Join(parts[:i+1]...)
		if err := ensureDeployDir(parent, part, uint32(mode.Perm())); err != nil {
			return fmt.Errorf("/%s: %w", current, err)
		}
		if i == len(parts)-1 {
			break
		}
		next, err := unix.Openat(parent, part, deployDirFlags, 0)
		if err != nil {
			return fmt.Errorf("/%s: open directory without following symlinks: %w", current, err)
		}
		_ = unix.Close(parent)
		parent = next
	}
	return nil
}

func ensureDeployDir(parent int, name string, mode uint32) error {
	var info unix.Stat_t
	// Descriptor-relative Lstat keeps every check within the opened parent.
	check := func() error {
		if err := unix.Fstatat(parent, name, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		switch info.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			return errors.New("deploy directory is a symlink")
		case unix.S_IFDIR:
			return nil
		default:
			return errors.New("deploy path is not a directory")
		}
	}
	if err := check(); !errors.Is(err, unix.ENOENT) {
		return err
	}

	// Set the mode inside a private staging directory. The final name is
	// published atomically, so changing that name cannot redirect the chmod.
	stageName := ".anvil-deploy-" + rand.Text()
	if err := unix.Mkdirat(parent, stageName, 0700); err != nil {
		return err
	}
	defer unix.Unlinkat(parent, stageName, unix.AT_REMOVEDIR)
	stage, err := openNewDeployDir(parent, stageName)
	if err != nil {
		return err
	}
	defer unix.Close(stage)
	if err := unix.Fstat(stage, &info); err != nil {
		return err
	}
	if int(info.Uid) != os.Geteuid() || info.Mode&0077 != 0 {
		return errors.New("deploy staging directory is not private")
	}
	if info.Mode&0700 != 0700 {
		if err := unix.Fchmod(stage, 0700); err != nil {
			return err
		}
	}
	const child = "directory"
	if err := unix.Mkdirat(stage, child, 0700); err != nil {
		return err
	}
	defer unix.Unlinkat(stage, child, unix.AT_REMOVEDIR)
	fd, err := openNewDeployDir(stage, child)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := deployDirChmod(fd, mode); err != nil {
		return err
	}
	if err := publishDeployDir(stage, child, parent, name); errors.Is(err, unix.EEXIST) {
		return check()
	} else {
		return err
	}
}
