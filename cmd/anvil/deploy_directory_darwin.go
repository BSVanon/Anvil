package main

import "golang.org/x/sys/unix"

func openNewDeployDir(parent int, name string) (int, error) {
	return unix.Openat(parent, name, deployDirFlags|unix.O_EVTONLY, 0)
}

func publishDeployDir(from int, oldName string, to int, newName string) error {
	return unix.RenameatxNp(from, oldName, to, newName, unix.RENAME_EXCL)
}
