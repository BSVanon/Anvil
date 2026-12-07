package envelope

import (
	"errors"
	"testing"
	"time"
)

// A prune whose scan faults must not record an undercount as loaded; the next
// count after the fault clears rescans and is correct.
func TestPrunePinScanFaultLeavesCountUnloaded(t *testing.T) {
	s := pinTestStore(t)
	a, aPub := pinKey(t)
	now := time.Now().Unix()
	mustPost(t, s, a, "app:prn", "x", now, false, tokenRule(aPub))
	if cached, disk := pinCountAndDisk(s); cached != 1 || disk != 1 {
		t.Fatalf("setup count = %d, %d", cached, disk)
	}
	s.pinMu.Lock()
	s.pinCount = expiringPinCount{n: 0, loaded: true} // stale undercount
	s.pinMu.Unlock()

	testPinCountIterErr = func() error { return errors.New("injected scan fault") }
	t.Cleanup(func() { testPinCountIterErr = nil })
	s.pruneExpiredPins()
	s.pinMu.Lock()
	loaded := s.pinCount.loaded
	s.pinMu.Unlock()
	if loaded {
		t.Fatal("a faulted prune marked the count loaded")
	}

	testPinCountIterErr = nil
	s.pinMu.Lock()
	n, err := s.expiringCountLocked(time.Now().UnixMilli())
	s.pinMu.Unlock()
	if err != nil || n != 1 {
		t.Fatalf("count after the fault cleared = %d, %v; want 1", n, err)
	}
}
