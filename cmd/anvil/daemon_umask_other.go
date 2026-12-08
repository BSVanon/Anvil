//go:build !unix

package main

const daemonUmask = 0o077

// setProcessUmask is a no-op where the platform has no umask.
func setProcessUmask(mask int) int { return mask }
