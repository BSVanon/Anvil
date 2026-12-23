//go:build linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// upgradeLockHeld reports whether a process holds a flock on lockPath. It reads
// the kernel's lock table instead of trying the lock, so the daemon can never
// make a root upgrade find the lock busy. A missing lock file means no upgrade
// has run since boot. When the answer cannot be found out it says true: the
// node then keeps its saved settings waiting rather than restart during an
// upgrade.
func upgradeLockHeld(lockPath, procLocks string) bool {
	info, err := os.Stat(lockPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	dev := uint64(stat.Dev)
	want := fmt.Sprintf("%02x:%02x:%d", unix.Major(dev), unix.Minor(dev), stat.Ino)
	table, err := os.ReadFile(procLocks)
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(table), "\n") {
		if !strings.Contains(line, "FLOCK") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if field == want {
				return true
			}
		}
	}
	return false
}
