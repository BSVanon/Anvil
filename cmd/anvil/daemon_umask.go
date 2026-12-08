package main

// applyDaemonUmask makes every file and directory the daemon creates from
// here on private to the node's account. runNode calls it before any store
// is opened. It is the long-running daemon's entry only: in-process tests
// that check file modes never run it.
func applyDaemonUmask() int { return setProcessUmask(daemonUmask) }
