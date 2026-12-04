package capbox

import (
	"sync"
	"time"
)

// rateLimiter is a token bucket per box, in memory. A box's bucket holds up
// to its rate per minute and refills at that rate. Only boxes that passed the
// secret check get a bucket, so the set is bounded by the boxes that exist;
// idle buckets are swept.
type rateLimiter struct {
	mu        sync.Mutex
	now       func() time.Time
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(now func() time.Time) *rateLimiter {
	return &rateLimiter{now: now, buckets: make(map[string]*bucket)}
}

// allow takes one token from id's bucket.
func (l *rateLimiter) allow(id string, perMinute int) bool {
	if perMinute < 1 {
		perMinute = 1
	}
	capacity := float64(perMinute)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweep(now)
	b, ok := l.buckets[id]
	if !ok {
		b = &bucket{tokens: capacity, last: now}
		l.buckets[id] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * capacity / 60
		if b.tokens > capacity {
			b.tokens = capacity
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweep drops buckets idle long enough to be full again. Callers hold mu.
func (l *rateLimiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	for id, b := range l.buckets {
		if now.Sub(b.last) > defaultLimiterIdleExpiry {
			delete(l.buckets, id)
		}
	}
}
