//go:build !linux && !windows

package main

import "golang.org/x/sys/unix"

// txFolderPathOpenFlag is a read-only open where the system has no O_PATH.
const txFolderPathOpenFlag = unix.O_RDONLY
