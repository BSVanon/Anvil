//go:build !linux

package main

// upgradeLockHeld cannot read the lock table off Linux, and the daemon restart
// that the self-restart relies on is a systemd feature, so it answers true: a
// node on another system keeps its saved settings waiting.
func upgradeLockHeld(string, string) bool { return true }
