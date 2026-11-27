//go:build linux || darwin

package main

import (
	"os"
	"syscall"
)

// applyIdentityOwner gives f the owner and group recorded in info.
func applyIdentityOwner(f *os.File, info os.FileInfo) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = f.Chown(int(stat.Uid), int(stat.Gid))
	}
}
