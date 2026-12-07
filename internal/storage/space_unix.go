//go:build !windows

package storage

import (
	"math"
	"syscall"
)

// DiskFree answers the bytes an unprivileged writer may still use on the
// filesystem holding path.
func DiskFree(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	free := uint64(stat.Bavail) * uint64(stat.Bsize)
	if free > math.MaxInt64 {
		return math.MaxInt64, nil
	}
	return int64(free), nil
}

// DiskID names the filesystem holding path, so caps on one disk can be added.
func DiskID(path string) (uint64, error) {
	var stat syscall.Stat_t
	if err := syscall.Stat(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Dev), nil //nolint:unconvert // Dev is not uint64 on every platform
}
