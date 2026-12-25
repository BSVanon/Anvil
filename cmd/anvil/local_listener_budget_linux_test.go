package main

import (
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// slowScans replaces the table reader with one whose every read takes scan and
// answers from results in turn (the last answer repeats). It counts the reads.
func slowScans(t *testing.T, scan time.Duration, results ...peerStatus) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	saved := scanPeerTables
	scanPeerTables = func(_, _ *net.TCPAddr) (uint32, peerStatus) {
		i := int(calls.Add(1)) - 1
		time.Sleep(scan)
		return 4242, results[min(i, len(results)-1)]
	}
	t.Cleanup(func() { scanPeerTables = saved })
	return &calls
}

func budgetConn() fakeConn {
	return fakeConn{local: tcp("127.0.0.1", 50000), remote: tcp("127.0.0.1", 9333)}
}

// The wait is a hard budget: a read that ends after it is not used, even when
// it found an owner, and the answer arrives by the budget plus that one read.
func TestPollingBudgetIsHardAndNeverUsesALateRead(t *testing.T) {
	shortAcceptWait(t, 200*time.Millisecond)
	// The first read ends inside the budget with no owner; the second starts
	// inside it, ends 100 ms after it, and finds one.
	calls := slowScans(t, 150*time.Millisecond, peerNotOwned, peerOwned)
	started := time.Now()
	uid, status := peerSocketOwner(budgetConn())
	elapsed := time.Since(started)
	if status != peerUnaccepted || uid != 0 {
		t.Fatalf("uid=%d status=%v, want peerUnaccepted: the owned read ended after the budget", uid, status)
	}
	if elapsed > 200*time.Millisecond+150*time.Millisecond+100*time.Millisecond {
		t.Fatalf("answered after %v, want the 200ms budget plus one 150ms read", elapsed)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("%d reads, want 2", got)
	}
}

// The last pause is cut to the time left, so no read starts after expiry: a
// read that ends just before the budget does not buy another pause and read.
func TestPollingBudgetCutsTheLastPauseAndStartsNoReadAfterExpiry(t *testing.T) {
	shortAcceptWait(t, 100*time.Millisecond)
	saved := listenerAcceptPoll
	// The pause is far longer than the time left, so a pause that is not cut
	// to the time left overshoots the bound below by about a second.
	listenerAcceptPoll = time.Second
	t.Cleanup(func() { listenerAcceptPoll = saved })
	// The read ends at about 60 ms and, after a pause cut to the 40 ms left,
	// the budget is spent: no second read may start, and no owner may be used.
	calls := slowScans(t, 60*time.Millisecond, peerNotOwned, peerOwned)
	started := time.Now()
	_, status := peerSocketOwner(budgetConn())
	elapsed := time.Since(started)
	if status != peerUnaccepted {
		t.Fatalf("status=%v, want peerUnaccepted", status)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("%d reads, want 1: no read starts after the budget", got)
	}
	if elapsed > 100*time.Millisecond+60*time.Millisecond {
		t.Fatalf("answered after %v, want by the 100ms budget (the pause cut to the time left)", elapsed)
	}
}

// An owner found inside the budget still wins.
func TestPollingBudgetKeepsAnOwnerFoundInTime(t *testing.T) {
	shortAcceptWait(t, 300*time.Millisecond)
	calls := slowScans(t, 20*time.Millisecond, peerNotOwned, peerNotOwned, peerOwned)
	uid, status := peerSocketOwner(budgetConn())
	if status != peerOwned || uid != 4242 {
		t.Fatalf("uid=%d status=%v, want the owner found on the third read", uid, status)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("%d reads, want 3", got)
	}
}
