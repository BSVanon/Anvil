//go:build linux || darwin

package main

import (
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const maxUnitFileSize = 1 << 20

func readTrustedUnit(path string, rootUID int) ([]byte, bool) {
	before, err := os.Lstat(path)
	if err != nil || !trustedRootFile(before, rootUID) {
		return nil, false
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	after, err := file.Stat()
	if err != nil || !trustedRootFile(after, rootUID) || !os.SameFile(before, after) || after.Size() > maxUnitFileSize {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxUnitFileSize+1))
	return raw, err == nil && len(raw) <= maxUnitFileSize
}

func trustedRootFile(info os.FileInfo, rootUID int) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && int(stat.Uid) == rootUID && info.Mode().Perm()&0022 == 0
}
