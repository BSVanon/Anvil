package main

import (
	"encoding/binary"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// pathOwnerUID returns the user that owns path.
func pathOwnerUID(path string) (uint32, bool) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, false
	}
	return st.Uid, true
}

// procNetTables are the kernel's IPv4 and IPv6 TCP socket tables; a test
// points them at crafted tables.
var procNetTables = []string{"/proc/net/tcp", "/proc/net/tcp6"}

// listenerAcceptWait is the polling budget of peerSocketOwner for a listener
// that has not accepted a connection yet; listenerAcceptPoll is the pause
// between two reads of the tables. A node accepts within milliseconds. A test
// may shorten the wait.
var (
	listenerAcceptWait = 2 * time.Second
	listenerAcceptPoll = 5 * time.Millisecond
)

// scanPeerTables reads the socket tables once; a test replaces it with a
// scanner of a set duration.
var scanPeerTables = readPeerSocketOwner

// peerSocketOwner returns the user that owns the far end of a connection
// this process opened to its own host. Both ends are in this network
// namespace, so the kernel's TCP tables hold the accepting socket as the row
// whose local address is our remote address and whose remote address is our
// local address; its uid column is the socket's owner as the kernel reports
// it, and the check trusts that uid. Reading it after the connect and before
// the first write leaves no gap to race.
//
// Until the listener accepts, the kernel has no owning socket for the row: an
// unowned row can show uid 0 or the overflow uid (65534 in a user namespace)
// and inode 0, either of which would read as a real user. Such a row is not
// owned. The lookup polls for the accept within a budget of listenerAcceptWait
// and then reports peerUnaccepted. The budget is hard: the expiry is checked
// before each read of the tables and before its result is used, so a read that
// ends after the budget counts for nothing, and the last pause is cut to the
// time left. A read in progress at expiry can still run past it by its own
// duration.
func peerSocketOwner(conn net.Conn) (uint32, peerStatus) {
	local, lok := conn.LocalAddr().(*net.TCPAddr)
	remote, rok := conn.RemoteAddr().(*net.TCPAddr)
	if !lok || !rok {
		return 0, peerUnreadable
	}
	deadline := time.Now().Add(listenerAcceptWait)
	for {
		if !time.Now().Before(deadline) {
			return 0, peerUnaccepted
		}
		uid, status := scanPeerTables(remote, local)
		if !time.Now().Before(deadline) {
			return 0, peerUnaccepted
		}
		if status != peerNotOwned {
			return uid, status
		}
		time.Sleep(min(listenerAcceptPoll, time.Until(deadline)))
	}
}

// readPeerSocketOwner reads the tables once. An owned row wins over a row
// that is not owned, in any table.
func readPeerSocketOwner(local, remote *net.TCPAddr) (uint32, peerStatus) {
	read, notOwned := false, false
	for _, table := range procNetTables {
		data, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		read = true
		switch uid, status := socketTableOwner(string(data), local, remote); status {
		case peerOwned:
			return uid, peerOwned
		case peerNotOwned:
			notOwned = true
		}
	}
	switch {
	case notOwned:
		return 0, peerNotOwned
	case read:
		return 0, peerNoRow
	}
	return 0, peerUnreadable
}

// socketTableOwner finds the rows of a /proc/net/tcp or tcp6 table with the
// given local and remote endpoints. A row with a socket inode is owned and its
// uid is returned; a row with inode 0 has no owning socket yet (a connection
// not accepted, or a TIME_WAIT leftover), so it is peerNotOwned and never
// owned. Of several matching rows the owned one wins.
func socketTableOwner(table string, local, remote *net.TCPAddr) (uint32, peerStatus) {
	status := peerNoRow
	for _, line := range strings.Split(table, "\n")[1:] {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		rowLocal, lok := parseProcEndpoint(fields[1])
		rowRemote, rok := parseProcEndpoint(fields[2])
		if !lok || !rok || !sameEndpoint(rowLocal, local) || !sameEndpoint(rowRemote, remote) {
			continue
		}
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil || inode == 0 {
			status = peerNotOwned
			continue
		}
		uid, err := strconv.ParseUint(fields[7], 10, 32)
		if err != nil {
			return 0, peerNoRow
		}
		return uint32(uid), peerOwned
	}
	return 0, status
}

func sameEndpoint(a, b *net.TCPAddr) bool {
	return a.Port == b.Port && a.IP.Equal(b.IP)
}

// parseProcEndpoint reads "ADDR:PORT" as /proc/net/tcp prints it: the
// address as 32-bit words in host byte order, the port in hex.
func parseProcEndpoint(field string) (*net.TCPAddr, bool) {
	at := strings.IndexByte(field, ':')
	if at < 0 || (at != 8 && at != 32) {
		return nil, false
	}
	port, err := strconv.ParseUint(field[at+1:], 16, 16)
	if err != nil {
		return nil, false
	}
	ip := make(net.IP, at/2)
	for word := 0; word < at/8; word++ {
		value, err := strconv.ParseUint(field[word*8:word*8+8], 16, 32)
		if err != nil {
			return nil, false
		}
		binary.NativeEndian.PutUint32(ip[word*4:], uint32(value))
	}
	return &net.TCPAddr{IP: ip, Port: int(port)}, true
}
