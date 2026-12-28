//go:build linux || darwin

package fsutil

import (
	"os"
	"syscall"
)

// StatOwner extracts the UID and GID from file metadata when available.
func StatOwner(info os.FileInfo) (uid, gid int, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}
