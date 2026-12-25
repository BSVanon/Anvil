package main

import (
	"net"
	"os"
	"strings"
	"time"
)

// connectionPendingAt reports whether the kernel holds an established
// connection to addr that the listener has not accepted: a row whose local
// address is addr, in state ESTABLISHED, with no owning socket (inode 0).
func connectionPendingAt(addr *net.TCPAddr) bool {
	for _, table := range procNetTables {
		data, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		lines := strings.Split(string(data), "\n")
		for _, line := range lines[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != "01" || fields[9] != "0" {
				continue
			}
			if local, ok := parseProcEndpoint(fields[1]); ok && sameEndpoint(local, addr) {
				return true
			}
		}
	}
	return false
}

// waitConnectionPending blocks until a connection to addr is pending, the
// stop channel closes or five seconds pass, and reports whether it saw one.
// The delayed-accept servers use it so their delay starts only once a client
// is already waiting: a server that slept before the client dialed would
// accept at once and leave the unaccepted case untested.
func waitConnectionPending(addr net.Addr, stop <-chan struct{}) bool {
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if connectionPendingAt(tcpAddr) {
			return true
		}
		select {
		case <-stop:
			return false
		case <-time.After(2 * time.Millisecond):
		}
	}
	return false
}
