//go:build unix

package main

import "syscall"

// daemonUmask is the process umask the daemon runs under: files it creates
// are readable by the daemon alone, and new directories are 0700.
const daemonUmask = 0o077

// setProcessUmask sets the process umask and returns the previous one.
func setProcessUmask(mask int) int { return syscall.Umask(mask) }
