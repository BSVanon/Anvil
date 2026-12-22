package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func openNewDeployDir(parent int, name string) (int, error) {
	fd, err := unix.Openat(parent, name, deployDirFlags, 0)
	if !errors.Is(err, unix.EACCES) {
		return fd, err
	}

	// A restrictive umask can remove even the owner's permissions. Restore
	// them through a path descriptor so the normal directory open can work.
	fd, err = unix.Openat(parent, name, unix.O_PATH|deployDirFlags, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(fd)
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return -1, err
	}
	if int(info.Uid) != os.Geteuid() || info.Mode&0077 != 0 {
		return -1, unix.EACCES
	}
	if err := unix.Fchmodat(fd, "", 0700, unix.AT_EMPTY_PATH); err != nil {
		return -1, err
	}
	opened, err := unix.Openat(fd, ".", deployDirFlags, 0)
	if err != nil {
		return -1, err
	}
	return opened, nil
}

func publishDeployDir(from int, oldName string, to int, newName string) error {
	return unix.Renameat2(from, oldName, to, newName, unix.RENAME_NOREPLACE)
}
