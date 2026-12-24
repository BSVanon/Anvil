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

// listenerAcceptWait bounds how long peerSocketOwner waits for a listener to
// accept a connection it has not accepted yet; listenerAcceptPoll is the
// pause between two reads of the tables. A node accepts within milliseconds.
// A test may shorten the wait.
var (
	listenerAcceptWait = 2 * time.Second
	listenerAcceptPoll = 5 * time.Millisecond
)

// peerSocketOwner returns the user that owns the far end of a connection
// this process opened to its own host. Both ends are in this network
// namespace, so the kernel's TCP tables hold the accepting socket as the row
// whose local address is our remote address and whose remote address is our
// local address; its uid column is the accepting process's user. Reading it
// after the connect and before the first write leaves no gap to race.
//
// Until the listener accepts, the kernel has no owning socket for the row: it
// shows uid 0 and inode 0, which would read as root. Such a row is not owned.
// The lookup waits up to listenerAcceptWait for the accept and then reports
// peerUnaccepted.
func peerSocketOwner(conn net.Conn) (uint32, peerStatus) {
	local, lok := conn.LocalAddr().(*net.TCPAddr)
	remote, rok := conn.RemoteAddr().(*net.TCPAddr)
	if !lok || !rok {
		return 0, peerUnreadable
	}
	deadline := time.Now().Add(listenerAcceptWait)
	for {
		uid, status := readPeerSocketOwner(remote, local)
		if status != peerNotOwned {
			return uid, status
		}
		if !time.Now().Before(deadline) {
			return 0, peerUnaccepted
		}
		time.Sleep(listenerAcceptPoll)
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
