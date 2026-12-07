package peerhygiene

import (
	"fmt"
	"testing"
	"time"
)

type backoffClock struct{ now time.Time }

func (c *backoffClock) read() time.Time         { return c.now }
func (c *backoffClock) advance(d time.Duration) { c.now = c.now.Add(d) }

func newTestSyncBackoff(base, max time.Duration) (*SyncBackoff, *backoffClock) {
	clock := &backoffClock{now: time.Unix(1_000_000, 0)}
	return newSyncBackoff(base, max, clock.read), clock
}

// A pair that failed is skipped until its window ends, and each failure after
// a window ran out doubles the window up to the cap.
func TestSyncBackoffDoublesToTheCap(t *testing.T) {
	const interval = 30 * time.Minute
	backoff, clock := newTestSyncBackoff(interval, 4*interval)
	if !backoff.Allow("peer", "tm_a") {
		t.Fatal("an unknown pair was not allowed")
	}
	for i, want := range []time.Duration{interval, 2 * interval, 4 * interval, 4 * interval, 4 * interval} {
		window, until, tracked := backoff.Fail("peer", "tm_a")
		if !tracked || window != want {
			t.Fatalf("failure %d: window = %v tracked = %v, want %v", i+1, window, tracked, want)
		}
		if got := until.Sub(clock.now); got != want+interval/2 {
			t.Fatalf("failure %d: until is %v ahead, want %v", i+1, got, want+interval/2)
		}
		if backoff.Allow("peer", "tm_a") {
			t.Fatalf("failure %d: the pair was allowed inside its window", i+1)
		}
		// Every scheduled run inside the window skips the pair; the first run
		// past it pulls, even one that reaches the pair a little early.
		runs := int(want / interval)
		for run := 1; run <= runs; run++ {
			clock.advance(interval)
			if backoff.Allow("peer", "tm_a") {
				t.Fatalf("failure %d: run %d of %d inside the window was allowed", i+1, run, runs)
			}
		}
		clock.advance(interval - interval/4)
		if !backoff.Allow("peer", "tm_a") {
			t.Fatalf("failure %d: the run after the window was skipped", i+1)
		}
	}
}

// The window's edge sits half a base past its length, so the run that lands
// on the edge behaves the same whether it reaches the pair a little sooner or
// a little later than the failed run did.
func TestSyncBackoffFirstFailureSkipsExactlyTheNextRun(t *testing.T) {
	const interval = time.Hour
	for _, jitter := range []time.Duration{-10 * time.Minute, 0, 10 * time.Minute} {
		backoff, clock := newTestSyncBackoff(interval, 24*time.Hour)
		backoff.Fail("peer", "tm_a")
		clock.advance(interval + jitter)
		if backoff.Allow("peer", "tm_a") {
			t.Fatalf("jitter %v: the next run pulled a pair that had just failed", jitter)
		}
		clock.advance(interval)
		if !backoff.Allow("peer", "tm_a") {
			t.Fatalf("jitter %v: the run after next still skipped the pair", jitter)
		}
	}
}

func TestSyncBackoffClearResetsTheWindow(t *testing.T) {
	const interval = time.Minute
	backoff, clock := newTestSyncBackoff(interval, time.Hour)
	backoff.Fail("peer", "tm_a")
	clock.advance(2 * interval)
	if window, _, _ := backoff.Fail("peer", "tm_a"); window != 2*interval {
		t.Fatalf("second window = %v, want %v", window, 2*interval)
	}
	if !backoff.Clear("peer", "tm_a") {
		t.Fatal("Clear did not report a pair that was backing off")
	}
	if !backoff.Allow("peer", "tm_a") {
		t.Fatal("a cleared pair was not allowed")
	}
	if window, _, _ := backoff.Fail("peer", "tm_a"); window != interval {
		t.Fatalf("window after a clear = %v, want the base %v", window, interval)
	}
	if backoff.Clear("peer", "tm_b") {
		t.Fatal("Clear reported a pair that never backed off")
	}
}

// Pairs are independent: one pair's failures neither skip nor widen another
// topic's window with the same peer.
func TestSyncBackoffPairsAreIndependent(t *testing.T) {
	backoff, _ := newTestSyncBackoff(time.Minute, time.Hour)
	backoff.Fail("peer", "tm_a")
	if !backoff.Allow("peer", "tm_b") || !backoff.Allow("other", "tm_a") {
		t.Fatal("a failure of one pair skipped another")
	}
}

// A failure recorded while the pair is still inside its window (a caller that
// pulled without asking) restarts the window but does not widen it.
func TestSyncBackoffFailInsideWindowDoesNotEscalate(t *testing.T) {
	backoff, _ := newTestSyncBackoff(time.Minute, time.Hour)
	backoff.Fail("peer", "tm_a")
	if window, _, _ := backoff.Fail("peer", "tm_a"); window != time.Minute {
		t.Fatalf("window = %v, want it unchanged at %v", window, time.Minute)
	}
}

func TestSyncBackoffTableIsBounded(t *testing.T) {
	backoff, clock := newTestSyncBackoff(time.Minute, time.Hour)
	for i := 0; i < maxSyncBackoffPairs; i++ {
		if _, _, tracked := backoff.Fail(fmt.Sprintf("peer-%d", i), "tm_a"); !tracked {
			t.Fatalf("pair %d was not tracked below the bound", i)
		}
	}
	if _, _, tracked := backoff.Fail("one-more", "tm_a"); tracked {
		t.Fatal("a pair past the bound was tracked while every window was open")
	}
	if !backoff.Allow("one-more", "tm_a") {
		t.Fatal("an untracked pair was skipped")
	}
	clock.advance(time.Hour)
	if _, _, tracked := backoff.Fail("one-more", "tm_a"); !tracked {
		t.Fatal("expired windows were not pruned to make room")
	}
	if len(backoff.pairs) != 1 {
		t.Fatalf("table holds %d pairs after pruning, want 1", len(backoff.pairs))
	}
}

func TestSyncBackoffDefaultsAndNil(t *testing.T) {
	backoff := NewSyncBackoff(0, 0)
	if backoff.base != 30*time.Minute || backoff.max != backoff.base {
		t.Fatalf("defaults: base %v max %v", backoff.base, backoff.max)
	}
	var none *SyncBackoff
	if !none.Allow("peer", "tm_a") || none.Clear("peer", "tm_a") {
		t.Fatal("a nil backoff must allow every pull and hold nothing")
	}
	if _, _, tracked := none.Fail("peer", "tm_a"); tracked {
		t.Fatal("a nil backoff recorded a failure")
	}
}
