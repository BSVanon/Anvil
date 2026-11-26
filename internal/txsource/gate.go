package txsource

import (
	"sync"
	"time"
)

// gate paces one provider client-side: it refuses — never blocks — a call
// that would exceed the provider's published rate, refuses every call
// during a cool-down window after a 429, and, for a provider with a daily
// cap (Bitails), refuses once that day's count is spent. "Refuses" means
// the caller tries its next provider immediately. These clients are
// reached from synchronous HTTP handlers (ServeContent, GET /tx/{txid}/
// beef), and a provider's own up-to-60-second 429 cool-down must never
// stall a request that long, so this adapts internal/spendwatch's
// pacing idea (a Retry-After-or-default cool-down, reset by success) from
// "wait" to "skip": spendwatch's caller is a background poll loop that can
// afford to block, and these cannot.
type gate struct {
	gap      time.Duration // minimum spacing between requests
	dailyCap int           // 0 = no daily cap (WhatsOnChain, BananaBlocks)

	mu           sync.Mutex
	last         time.Time // start time of the most recently allowed request
	blockedUntil time.Time // set after a 429
	dayKey       string    // UTC date dayCount is counting
	dayCount     int
}

func newGate(gap time.Duration, dailyCap int) *gate {
	return &gate{gap: gap, dailyCap: dailyCap}
}

// allow reports whether a request may start now, reserving it (and, with
// a daily cap, counting it) if so. A request that is allowed but then
// fails for an unrelated reason (network error, a non-429 status) still
// counts against the gap and the daily cap — safe in the direction that
// matters, since it can only make this node use a provider less than its
// real limit allows, never more.
func (g *gate) allow() bool {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.blockedUntil) {
		return false
	}
	if g.dailyCap > 0 {
		key := now.UTC().Format("2006-01-02")
		if key != g.dayKey {
			g.dayKey, g.dayCount = key, 0
		}
		if g.dayCount >= g.dailyCap {
			return false
		}
	}
	if !g.last.IsZero() && now.Sub(g.last) < g.gap {
		return false
	}
	g.last = now
	if g.dailyCap > 0 {
		g.dayCount++
	}
	return true
}

// rateLimited starts a cool-down after a 429: for retryAfter if given,
// else 60 seconds, per this package's operator rules. The hold is capped
// at an hour, matching internal/spendwatch/woc.go's retryAfter convention.
func (g *gate) rateLimited(retryAfter time.Duration) {
	hold := retryAfter
	if hold <= 0 {
		hold = 60 * time.Second
	}
	if hold > time.Hour {
		hold = time.Hour
	}
	until := time.Now().Add(hold)
	g.mu.Lock()
	defer g.mu.Unlock()
	if until.After(g.blockedUntil) {
		g.blockedUntil = until
	}
}
