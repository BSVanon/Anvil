package relay

import (
	"math"
	"sync"
	"time"
)

// limiter is a token bucket per owner, in memory. A bucket holds up to the
// per-minute rate and refills at that rate; idle buckets are swept.
type limiter struct {
	mu        sync.Mutex
	now       func() time.Time
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

const limiterIdleExpiry = 2 * time.Minute

func newLimiter(now func() time.Time) *limiter {
	return &limiter{now: now, buckets: make(map[string]*bucket)}
}

// take takes one token from key's bucket. With none left it reports the
// whole seconds until the next, at least one.
func (l *limiter) take(key string, perMinute int) (bool, time.Duration) {
	if perMinute < 1 {
		perMinute = 1
	}
	capacity := float64(perMinute)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: capacity, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(capacity, b.tokens+elapsed*capacity/60)
	}
	b.last = now
	if b.tokens < 1 {
		wait := math.Max(1, math.Ceil((1-b.tokens)*60/capacity))
		return false, time.Duration(wait) * time.Second
	}
	b.tokens--
	return true, 0
}

// sweep drops buckets idle long enough to be full again. Callers hold mu.
func (l *limiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for key, b := range l.buckets {
		if now.Sub(b.last) > limiterIdleExpiry {
			delete(l.buckets, key)
		}
	}
}
