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
