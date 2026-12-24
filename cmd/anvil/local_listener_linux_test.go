package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSocketTableOwnerReadsTheAcceptingSocket(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, _ := listener.Accept()
		accepted <- conn
	}()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer func() { _ = (<-accepted).Close() }()
	uid, status := peerSocketOwner(conn)
	if status != peerOwned || int(uid) != os.Geteuid() {
		t.Fatalf("owner=%d status=%v, want this process's user %d", uid, status, os.Geteuid())
	}
}

func TestParseProcEndpointAndTable(t *testing.T) {
	endpoint, ok := parseProcEndpoint(procIPv4(net.IPv4(127, 0, 0, 1), 9333))
	if !ok || endpoint.Port != 9333 || !endpoint.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("endpoint=%v ok=%v", endpoint, ok)
	}
	local, remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9333}, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}
	table := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		fmt.Sprintf("   0: %s %s 01 00000000:00000000 00:00000000 00000000  1234        0 11 1 0\n", procIPv4(local.IP, 9333), procIPv4(remote.IP, 50000)) +
		fmt.Sprintf("   1: %s %s 01 00000000:00000000 00:00000000 00000000  4321        0 12 1 0\n", procIPv4(local.IP, 9333), procIPv4(remote.IP, 50001))
	if uid, status := socketTableOwner(table, local, remote); status != peerOwned || uid != 1234 {
		t.Fatalf("uid=%d status=%v", uid, status)
	}
	if _, status := socketTableOwner(table, local, &net.TCPAddr{IP: remote.IP, Port: 50009}); status != peerNoRow {
		t.Fatalf("an unrelated connection matched a row: status=%v", status)
	}
	for _, bad := range []string{"", "0100007F", "0100007F:ZZ", "0100007:2467"} {
		if _, ok := parseProcEndpoint(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
	}
}

func procIPv4(ip net.IP, port int) string {
	word := binary.NativeEndian.Uint32(ip.To4())
	return fmt.Sprintf("%08X:%04X", word, port)
}

// fakeConn is a connection that only knows its two addresses.
type fakeConn struct {
	net.Conn
	local, remote net.Addr
}

func (c fakeConn) LocalAddr() net.Addr  { return c.local }
func (c fakeConn) RemoteAddr() net.Addr { return c.remote }
func (c fakeConn) Close() error         { return nil }

// useProcTable points the socket-table lookup at a crafted table.
func useProcTable(t *testing.T, rows ...string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tcp")
	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	if err := os.WriteFile(path, []byte(header+strings.Join(rows, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := procNetTables
	procNetTables = []string{path}
	t.Cleanup(func() { procNetTables = saved })
}

// tableRow is an established row owned by a socket (inode 11).
func tableRow(local, remote *net.TCPAddr, uid int) string {
	return tableRowOf(local, remote, uid, 11, "01")
}

// tableRowOf is a row with the given uid, socket inode and state column. Inode
// 0 is what the kernel prints for a connection no socket owns yet.
func tableRowOf(local, remote *net.TCPAddr, uid, inode int, state string) string {
	return fmt.Sprintf("   0: %s %s %s 00000000:00000000 00:00000000 00000000  %d        0 %d 1 0\n",
		procIPv4(local.IP, local.Port), procIPv4(remote.IP, remote.Port), state, uid, inode)
}

func tcp(ip string, port int) *net.TCPAddr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: port} }

// The CLI's own end of the connection is a row too, always owned by the
// CLI's user. The lookup must pick the node's end: the row whose local
// address is the CLI's remote address.
func TestPeerSocketOwnerPicksTheAcceptingRowNotTheCLIsOwn(t *testing.T) {
	node, cli := tcp("127.0.0.1", 9333), tcp("127.0.0.1", 50000)
	useProcTable(t, tableRow(cli, node, 5678), tableRow(node, cli, 1234))
	uid, status := peerSocketOwner(fakeConn{local: cli, remote: node})
	if status != peerOwned || uid != 1234 {
		t.Fatalf("uid=%d status=%v, want the node's row, uid 1234", uid, status)
	}
}

func TestVerifyNodeListenerOnACraftedTable(t *testing.T) {
	savedUID := effectiveUID
	effectiveUID = func() int { return 4242 }
	t.Cleanup(func() { effectiveUID = savedUID; operatorNodeDataDir.Store(nil) })
	t.Setenv(trustedListenerUIDsEnv, "")
	node, cli := tcp("127.0.0.1", 9333), tcp("127.0.0.1", 50000)
	lan, lanCLI := tcp("10.9.8.7", 9333), tcp("10.9.8.6", 50000)
	for name, tc := range map[string]struct {
		table []string
		conn  fakeConn
		want  error
	}{
		"a trusted user's listener":         {[]string{tableRow(node, cli, 4242)}, fakeConn{local: cli, remote: node}, nil},
		"root's listener":                   {[]string{tableRow(node, cli, 0)}, fakeConn{local: cli, remote: node}, nil},
		"another user's listener":           {[]string{tableRow(node, cli, 1234)}, fakeConn{local: cli, remote: node}, errForeignListener},
		"a loopback peer with no row":       {[]string{tableRow(cli, node, 4242)}, fakeConn{local: cli, remote: node}, nil},
		"a local LAN address":               {[]string{tableRow(lan, lanCLI, 4242)}, fakeConn{local: lanCLI, remote: lan}, nil},
		"another user's LAN listener":       {[]string{tableRow(lan, lanCLI, 1234)}, fakeConn{local: lanCLI, remote: lan}, errForeignListener},
		"a LAN address of another host":     {[]string{tableRow(lanCLI, lan, 4242)}, fakeConn{local: lanCLI, remote: lan}, errNotLocalListener},
		"a LAN address with an empty table": {nil, fakeConn{local: lanCLI, remote: lan}, errNotLocalListener},
	} {
		t.Run(name, func(t *testing.T) {
			useProcTable(t, tc.table...)
			if err := verifyNodeListener(tc.conn); err != tc.want {
				t.Fatalf("err=%v, want %v", err, tc.want)
			}
		})
	}
	t.Run("an unreadable table lets any peer through", func(t *testing.T) {
		saved := procNetTables
		procNetTables = []string{filepath.Join(t.TempDir(), "missing")}
		t.Cleanup(func() { procNetTables = saved })
		if err := verifyNodeListener(fakeConn{local: lanCLI, remote: lan}); err != nil {
			t.Fatalf("err=%v", err)
		}
	})
}
