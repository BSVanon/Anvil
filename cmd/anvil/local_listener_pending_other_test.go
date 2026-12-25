//go:build unix && !linux

package main

import "net"

// Off Linux the listener check reads no socket table, so there is no pending
// state to observe and no ordering to force.
func waitConnectionPending(net.Addr, <-chan struct{}) bool { return true }
