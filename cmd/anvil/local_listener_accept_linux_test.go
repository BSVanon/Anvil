package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// untrustedRoot is the faked-root setup of the trust tests: the CLI is root,
// nothing is remembered, no extra user is listed, so this test's own user is
// not a trusted listener.
func untrustedRoot(t *testing.T) {
	t.Helper()
	asRootWithNoRememberedNode(t)
	t.Setenv(trustedListenerUIDsEnv, "")
}

// shortAcceptWait shortens the wait for a listener that never accepts.
func shortAcceptWait(t *testing.T, wait time.Duration) {
	t.Helper()
	saved := listenerAcceptWait
	listenerAcceptWait = wait
	t.Cleanup(func() { listenerAcceptWait = saved })
}

// rawListener is a loopback listener that accepts only when the test says so.
func rawListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func dialRaw(t *testing.T, listener net.Listener) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// lateServer accepts one connection delay after the kernel shows it pending.
// It starts before the client dials and does not sleep until a connection is
// waiting unaccepted, so the client's check always meets an unaccepted
// connection. acceptStart carries the instant just before Accept is called,
// or the zero time if no connection ever became pending.
type lateServer struct {
	accepted    chan net.Conn
	acceptStart chan time.Time
}

func acceptAfterPending(listener net.Listener, delay time.Duration) *lateServer {
	server := &lateServer{accepted: make(chan net.Conn, 1), acceptStart: make(chan time.Time, 1)}
	go func() {
		if !waitConnectionPending(listener.Addr(), nil) {
			server.acceptStart <- time.Time{}
			server.accepted <- nil
			return
		}
		time.Sleep(delay)
		server.acceptStart <- time.Now()
		conn, _ := listener.Accept()
		server.accepted <- conn
	}()
	return server
}

// decidedAfterTheAccept fails the test unless the decision at finished came
// after the server called accept: the verdict on a pending connection has to
// wait for the accept, whether it ends in trust or in refusal.
func (s *lateServer) decidedAfterTheAccept(t *testing.T, finished time.Time) {
	t.Helper()
	start := <-s.acceptStart
	if start.IsZero() {
		t.Fatal("the connection never showed as pending, so the unaccepted case was not tested")
	}
	if finished.Before(start) {
		t.Fatalf("decided %v before the server accepted: the verdict did not wait for the accept", start.Sub(finished))
	}
	if server := <-s.accepted; server != nil {
		_ = server.Close()
	}
}

// Before the listener calls accept(), the kernel's row for the connection
// shows uid 0 or the overflow uid (65534 in a user namespace) and inode 0:
// neither is an owner. The check trusts the socket uid the kernel reports, so
// a listener that has not accepted must never be trusted on that row, whatever
// user runs it.
func TestUnacceptedListenerIsNotTrustedAsRoot(t *testing.T) {
	untrustedRoot(t)
	shortAcceptWait(t, 300*time.Millisecond)
	listener := rawListener(t)
	conn := dialRaw(t, listener)
	started := time.Now()
	if err := verifyNodeListener(conn); err != errForeignListener {
		t.Fatalf("err=%v, want the foreign listener refusal for a listener that has not accepted", err)
	}
	if waited := time.Since(started); waited < 250*time.Millisecond {
		t.Fatalf("refused after %v, want a wait for the accept first", waited)
	}
}

// A listener that accepts late is judged by its real owner once it accepts:
// refused when that user is not trusted. The refusal comes after the accept.
func TestLateAcceptingListenerOfAnotherUserIsRefused(t *testing.T) {
	untrustedRoot(t)
	listener := rawListener(t)
	late := acceptAfterPending(listener, 200*time.Millisecond)
	conn := dialRaw(t, listener)
	err := verifyNodeListener(conn)
	finished := time.Now()
	if err != errForeignListener {
		t.Fatalf("err=%v, want the foreign listener refusal", err)
	}
	late.decidedAfterTheAccept(t, finished)
}

// An honest node that is slow to accept still works: the CLI's own user runs
// the listener and it is let through, but only once it has accepted.
func TestLateAcceptingListenerOfTheCLIsUserIsAllowed(t *testing.T) {
	savedUID := effectiveUID
	effectiveUID = os.Geteuid
	t.Cleanup(func() { effectiveUID = savedUID; operatorNodeDataDir.Store(nil) })
	operatorNodeDataDir.Store(nil)
	t.Setenv(trustedListenerUIDsEnv, "")
	listener := rawListener(t)
	late := acceptAfterPending(listener, 200*time.Millisecond)
	conn := dialRaw(t, listener)
	err := verifyNodeListener(conn)
	finished := time.Now()
	if err != nil {
		t.Fatalf("err=%v, want the slow listener of the CLI's own user let through", err)
	}
	late.decidedAfterTheAccept(t, finished)
}

// A listener that never accepts is refused at the bound, and the client
// writes nothing to it: the connection it later accepts carries no byte.
func TestNeverAcceptingListenerGetsNoRequestByte(t *testing.T) {
	untrustedRoot(t)
	shortAcceptWait(t, 300*time.Millisecond)
	listener := rawListener(t)
	request, err := http.NewRequest(http.MethodGet, "http://"+listener.Addr().String()+"/admin/node", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer secret")
	_, err = operatorLoopbackHTTP(5 * time.Second).Do(request)
	if listenerRefusal(err) != errForeignListener {
		t.Fatalf("err=%v, want the foreign listener refusal", err)
	}
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 512)
	if n, _ := server.Read(buf); n != 0 {
		t.Fatalf("the listener that never accepted was sent %d bytes: %q", n, buf[:n])
	}
}

// Crafted rows: an inode-0 row has no owner, and an owned row beats it.
func TestSocketTableOwnerNeedsAnInode(t *testing.T) {
	node, cli := tcp("127.0.0.1", 9333), tcp("127.0.0.1", 50000)
	unowned := tableRowOf(node, cli, 0, 0, "01")
	timeWait := tableRowOf(node, cli, 0, 0, "06")
	owned := tableRowOf(node, cli, 1234, 77, "01")
	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	for name, tc := range map[string]struct {
		rows   string
		status peerStatus
		uid    uint32
	}{
		"an inode-0 row alone":                  {unowned, peerNotOwned, 0},
		"a TIME_WAIT row alone":                 {timeWait, peerNotOwned, 0},
		"a TIME_WAIT row before the owned row":  {timeWait + owned, peerOwned, 1234},
		"a TIME_WAIT row after the owned row":   {owned + timeWait, peerOwned, 1234},
		"an unaccepted row before an owned one": {unowned + owned, peerOwned, 1234},
		"no matching row":                       {tableRowOf(cli, node, 1234, 77, "01"), peerNoRow, 0},
	} {
		t.Run(name, func(t *testing.T) {
			uid, status := socketTableOwner(header+tc.rows, node, cli)
			if status != tc.status || uid != tc.uid {
				t.Fatalf("uid=%d status=%v, want uid=%d status=%v", uid, status, tc.uid, tc.status)
			}
		})
	}
}

// An unowned row is refused after the wait on loopback and elsewhere alike;
// a row that is owned by the time of the next read is judged by its owner.
func TestVerifyNodeListenerOnUnownedCraftedRows(t *testing.T) {
	untrustedRoot(t)
	shortAcceptWait(t, 50*time.Millisecond)
	node, cli := tcp("127.0.0.1", 9333), tcp("127.0.0.1", 50000)
	lan, lanCLI := tcp("10.9.8.7", 9333), tcp("10.9.8.6", 50000)
	for name, tc := range map[string]struct {
		table string
		conn  fakeConn
		want  error
	}{
		"loopback, never owned": {tableRowOf(node, cli, 0, 0, "01"), fakeConn{local: cli, remote: node}, errForeignListener},
		"LAN, never owned":      {tableRowOf(lan, lanCLI, 0, 0, "01"), fakeConn{local: lanCLI, remote: lan}, errForeignListener},
		"root's owned row":      {tableRowOf(node, cli, 0, 5, "01"), fakeConn{local: cli, remote: node}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			useProcTable(t, tc.table)
			if err := verifyNodeListener(tc.conn); err != tc.want {
				t.Fatalf("err=%v, want %v", err, tc.want)
			}
		})
	}
}

// The IPv4 and IPv6 tables are read in turn. An owned row in either wins over
// a row that is not owned in the other, whichever table comes first.
func TestOwnedRowInOneTableBeatsAnUnownedRowInTheOther(t *testing.T) {
	node, cli := tcp("127.0.0.1", 9333), tcp("127.0.0.1", 50000)
	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	unowned := tableRowOf(node, cli, 0, 0, "01")
	owned := tableRowOf(node, cli, 1234, 77, "01")
	write := func(rows string) string {
		path := filepath.Join(t.TempDir(), "tcp")
		if err := os.WriteFile(path, []byte(header+rows), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	saved := procNetTables
	t.Cleanup(func() { procNetTables = saved })
	for name, tables := range map[string][]string{
		"unowned first": {write(unowned), write(owned)},
		"owned first":   {write(owned), write(unowned)},
	} {
		t.Run(name, func(t *testing.T) {
			procNetTables = tables
			uid, status := readPeerSocketOwner(node, cli)
			if status != peerOwned || uid != 1234 {
				t.Fatalf("uid=%d status=%v, want the owned row's uid 1234", uid, status)
			}
		})
	}
}
