//go:build !linux && !darwin

package fsutil

import "os"

// StatOwner reports that file ownership is unavailable on this platform.
func StatOwner(info os.FileInfo) (uid, gid int, ok bool) {
	return 0, 0, false
}
