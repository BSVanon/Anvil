package push

import (
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// countingListener accepts and counts connections on 127.0.0.1.
func countingListener(t *testing.T) (addr string, accepted *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted = &atomic.Int64{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String(), accepted
}

// A stored subscription that points at a private address (an older file, a
// registration the check would refuse) never gets a connection at send. The
// test installs no stub, so the hub uses the real netguard Public client, and
// it counts the connections a listener on 127.0.0.1 accepts: a plain
// "connection refused" would not do, because it also counts as a failure.
func TestSendToAPrivateEndpointNeverConnectsAndIsRefused(t *testing.T) {
	addr, accepted := countingListener(t)
	s := openTestStore(t, Limits{})
	putDirect(s, "stored", "https://"+addr+"/x")

	var logs lockedBuffer
	failedBefore := counterTotal(t, "push_failed")
	h := NewHub(s, Options{
		Window: testWindow, Subject: func() string { return "" },
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	t.Cleanup(func() { _ = h.Close() })
	h.MessageBoxArrival(testOwner, "inbox")

	deadline := time.Now().Add(3 * time.Second)
	for counterTotal(t, "push_failed") == failedBefore && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if counterTotal(t, "push_failed") == failedBefore {
		t.Fatal("a push to a private endpoint did not fail")
	}
	time.Sleep(100 * time.Millisecond) // a late connection would show here
	if n := accepted.Load(); n != 0 {
		t.Fatalf("the listener on 127.0.0.1 accepted %d connections; the send reached a private address", n)
	}
	if want := "class=" + netguard.ClassRefused; !strings.Contains(logs.String(), want) {
		t.Fatalf("the failure was not logged as %q: %q", want, logs.String())
	}
	if s.Count() != 1 {
		t.Fatal("a refused send dropped the subscription")
	}
	if strings.Contains(logs.String(), addr) {
		t.Fatal("the log names the endpoint")
	}
}
