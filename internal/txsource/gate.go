package txsource

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// gate paces one provider client-side. Its immediate operation reports why
// a call cannot start yet; higher-level searches first try every provider,
// then wait only for ordinary request gaps when no provider answered. A 429
// cool-down and, for Bitails, the daily cap remain skips for raw transaction
// and proof fetches. Spent-status resolution may wait out a cool-down after
// every other provider has failed, but it never waits on a daily cap.
type gate struct {
	gap         time.Duration // minimum spacing between requests
	dailyCap    int           // 0 = no daily cap (WhatsOnChain, BananaBlocks)
	rate        float64
	burst       int
	tokens      float64
	tokenAt     time.Time
	cooldownMin time.Duration
	cooldownMax time.Duration

	mu           sync.Mutex
	last         time.Time // start time of the most recently allowed request
	blockedUntil time.Time // set after a 429
	dayKey       string    // UTC date dayCount is counting
	dayCount     int
}

func newGate(gap time.Duration, dailyCap int) *gate {
	return newGateWithPolicy(gap, dailyCap, time.Minute, time.Hour)
}
func newGateWithPolicy(gap time.Duration, dailyCap int, cooldownMin, cooldownMax time.Duration) *gate {
	if cooldownMin <= 0 {
		cooldownMin = time.Minute
	}
	if cooldownMax < cooldownMin {
		cooldownMax = time.Hour
	}
	return &gate{gap: gap, dailyCap: dailyCap, rate: float64(time.Second) / float64(gap), burst: 1, cooldownMin: cooldownMin, cooldownMax: cooldownMax}
}

func newBurstGate(rate float64, burst, dailyCap int, cooldownMin, cooldownMax time.Duration) *gate {
	if rate <= 0 {
		rate = 1
	}
	if burst <= 0 {
		burst = 1
	}
	g := newGateWithPolicy(time.Duration(float64(time.Second)/rate), dailyCap, cooldownMin, cooldownMax)
	g.rate, g.burst = rate, burst
	return g
}

// GateRefusal is the error a provider's gate gives when it refuses a call
// right now, before any request is made: its pacing gap has not passed, a
// cool-down after a 429 is running, or (Bitails) its daily cap is spent.
// It wraps ErrMiss, so a caller that only asks "did this provider answer?"
// sees a plain miss. Until is the earliest time the gate could allow a
// call. DailyCap marks a refusal that frees only at the next UTC day;
// Cooldown marks a 429 hold. Raw fetches skip both, while spent-status waits
// out a cool-down but never a daily cap.
type GateRefusal struct {
	Provider string
	Until    time.Time
	DailyCap bool
	Cooldown bool
}

func (e *GateRefusal) Error() string {
	if e.DailyCap {
		return fmt.Sprintf("txsource: %s daily request cap is spent", e.Provider)
	}
	return fmt.Sprintf("txsource: %s is paced until %s", e.Provider, e.Until.UTC().Format(time.RFC3339Nano))
}

// Unwrap makes a refusal match ErrMiss.
func (e *GateRefusal) Unwrap() error { return ErrMiss }

// allow reports whether a request may start now, reserving it (and, with
// a daily cap, counting it) if so. A request that is allowed but then
// fails for an unrelated reason (network error, a non-429 status) still
// counts against the gap and the daily cap — safe in the direction that
// matters, since it can only make this node use a provider less than its
// real limit allows, never more.
func (g *gate) allow() bool {
	ok, _, _, _ := g.try(time.Now())
	return ok
}

// try is allow at now. When it refuses, until is the earliest time it
// could allow a request; capped and cooldown identify the two refusals that
// raw-transaction fetches must skip rather than wait for. The cap is checked
// first so a capped gate is always reported as capped.
func (g *gate) try(now time.Time) (ok bool, until time.Time, capped, cooldown bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dailyCap > 0 {
		key := now.UTC().Format("2006-01-02")
		if key != g.dayKey {
			g.dayKey, g.dayCount = key, 0
		}
		if g.dayCount >= g.dailyCap {
			y, m, d := now.UTC().Date()
			return false, time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC), true, false
		}
	}
	if now.Before(g.blockedUntil) {
		return false, g.blockedUntil, false, true
	}
	// A single-request burst is the legacy pacing mode. Keep it separate from
	// the token bucket: callers can change gap after construction and the old
	// gate read that field on every attempt.
	if g.burst == 1 {
		if !g.last.IsZero() && now.Sub(g.last) < g.gap {
			return false, g.last.Add(g.gap), false, false
		}
		g.last = now
		if g.dailyCap > 0 {
			g.dayCount++
		}
		return true, time.Time{}, false, false
	}
	if g.tokenAt.IsZero() {
		g.tokens, g.tokenAt = float64(g.burst), now
	} else {
		g.tokens = min(float64(g.burst), g.tokens+now.Sub(g.tokenAt).Seconds()*g.rate)
		g.tokenAt = now
	}
	if g.tokens < 1 {
		return false, now.Add(time.Duration((1 - g.tokens) / g.rate * float64(time.Second))), false, false
	}
	g.tokens--
	g.last = now
	if g.dailyCap > 0 {
		g.dayCount++
	}
	return true, time.Time{}, false, false
}

// refusal is try at time.Now, as an error: nil when the request is
// reserved, else a *GateRefusal for provider.
func (g *gate) refusal(provider string) error {
	ok, until, capped, cooldown := g.try(time.Now())
	if ok {
		return nil
	}
	return &GateRefusal{Provider: provider, Until: until, DailyCap: capped, Cooldown: cooldown}
}

// cooldownRefusal reports an active 429 hold without reserving a request.
// Callers that may wait for a short hold use this after a request has started
// the hold; unlike refusal, this observation cannot consume a gate slot.
func (g *gate) cooldownRefusal(provider string, now time.Time) *GateRefusal {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.blockedUntil) {
		return &GateRefusal{Provider: provider, Until: g.blockedUntil, Cooldown: true}
	}
	return nil
}

func (g *gate) cooldownMinimum() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cooldownMin
}

// wait blocks until the gate allows a request, reserving it, or until ctx
// ends (ctx's error). A daily-cap refusal comes back at once as a
// *GateRefusal: it is never waited on.
func (g *gate) wait(ctx context.Context, provider string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, until, capped, _ := g.try(time.Now())
		if ok {
			return nil
		}
		if capped {
			return &GateRefusal{Provider: provider, Until: until, DailyCap: true}
		}
		delay := time.Until(until)
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// rateLimited starts a cool-down after a 429: for retryAfter if given,
// else 60 seconds, per this package's operator rules. The hold is capped
// at an hour, matching internal/spendwatch/woc.go's retryAfter convention.
func (g *gate) rateLimited(retryAfter time.Duration) {
	hold := retryAfter
	if hold <= 0 {
		hold = g.cooldownMin
	}
	if hold > g.cooldownMax {
		hold = g.cooldownMax
	}
	until := time.Now().Add(hold)
	g.mu.Lock()
	defer g.mu.Unlock()
	if until.After(g.blockedUntil) {
		g.blockedUntil = until
	}
}
