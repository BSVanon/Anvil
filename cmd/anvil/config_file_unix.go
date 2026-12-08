//go:build unix

package main

import (
	"io/fs"
	"os"
	"syscall"
)

// fileGroupID is the owning group of a stat result, or -1 when unknown.
func fileGroupID(info fs.FileInfo) int {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(stat.Gid)
	}
	return -1
}

// openNoFollow opens a file for read, refusing a symbolic link.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
