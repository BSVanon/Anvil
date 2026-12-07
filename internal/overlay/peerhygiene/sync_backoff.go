package peerhygiene

import (
	"sync"
	"time"
)

// maxSyncBackoffPairs bounds the GASP backoff table. Pairs come from
// configured and discovered sync peers times hosted topics; past the bound a
// new failing pair is not tracked, so it is pulled at the normal cadence.
const maxSyncBackoffPairs = 4096

// SyncBackoff spaces out GASP pulls from one (peer, topic) pair that keeps
// failing or stalling, so a pair that cannot make progress stops costing the
// peer a full page of requests every sync cycle. The first failure skips the
// pair for one window of base (the sync interval); each further failure,
// recorded after the previous window ran out, doubles the window up to max.
// Clear forgets the pair. State is in memory: a restart starts every pair
// fresh, which costs at most one more attempt per pair.
//
// Runs are one interval apart, but a run can reach a pair a little sooner or
// later than the run before it did. So that the run landing on a window's edge
// does not sometimes pull and sometimes skip, a window ends half a base past
// its length: a window of N intervals skips the next N runs.
//
// A nil *SyncBackoff allows every pull and records nothing.
type SyncBackoff struct {
	mu    sync.Mutex
	now   func() time.Time
	base  time.Duration
	max   time.Duration
	pairs map[syncPair]*syncWindow
}

type syncPair struct{ peer, topic string }

type syncWindow struct {
	window time.Duration
	until  time.Time
}

// NewSyncBackoff returns a backoff whose first window is base and whose
// window never exceeds max. A max below base is raised to base.
func NewSyncBackoff(base, max time.Duration) *SyncBackoff {
	return newSyncBackoff(base, max, time.Now)
}

func newSyncBackoff(base, max time.Duration, now func() time.Time) *SyncBackoff {
	if base <= 0 {
		base = 30 * time.Minute
	}
	if max < base {
		max = base
	}
	return &SyncBackoff{now: now, base: base, max: max, pairs: make(map[syncPair]*syncWindow)}
}

// Allow reports whether the pair may be pulled now. A pair in its window is
// skipped, and the caller makes no network call for it.
func (b *SyncBackoff) Allow(peer, topic string) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.pairs[syncPair{peer, topic}]
	return state == nil || !b.now().Before(state.until)
}

// Fail records a failed or stalled pull and returns the window the pair now
// waits and the time from which it may be pulled again. tracked is false when
// the table is full and the pair could not be recorded.
func (b *SyncBackoff) Fail(peer, topic string) (window time.Duration, until time.Time, tracked bool) {
	if b == nil {
		return 0, time.Time{}, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	key := syncPair{peer, topic}
	state := b.pairs[key]
	switch {
	case state == nil:
		if len(b.pairs) >= maxSyncBackoffPairs {
			b.pruneExpiredLocked(now)
		}
		if len(b.pairs) >= maxSyncBackoffPairs {
			return 0, time.Time{}, false
		}
		state = &syncWindow{window: b.base}
		b.pairs[key] = state
	case !now.Before(state.until):
		state.window = min(2*state.window, b.max)
	}
	state.until = now.Add(state.window + b.base/2)
	return state.window, state.until, true
}

// Clear forgets the pair after a pull that progressed or caught up. It
// reports whether the pair had been backing off.
func (b *SyncBackoff) Clear(peer, topic string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key := syncPair{peer, topic}
	_, existed := b.pairs[key]
	delete(b.pairs, key)
	return existed
}

func (b *SyncBackoff) pruneExpiredLocked(now time.Time) {
	for key, state := range b.pairs {
		if !now.Before(state.until) {
			delete(b.pairs, key)
		}
	}
}
