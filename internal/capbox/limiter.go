package capbox

import (
	"math"
	"sync"
	"time"
)

// rateLimiter is a token bucket per key, in memory. A key's bucket holds up
// to its rate per minute and refills at that rate. Queue sends key it by box
// (only boxes that passed the secret check get a bucket). Claims key it by
// pool and by client address. Callers that accept attacker-selected keys can
// set a hard bucket limit. Idle buckets are swept.
type rateLimiter struct {
	mu         sync.Mutex
	now        func() time.Time
	buckets    map[string]*bucket
	maxBuckets int
	lastSweep  time.Time
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(now func() time.Time, maxBuckets ...int) *rateLimiter {
	limit := 0
	if len(maxBuckets) > 0 {
		limit = maxBuckets[0]
	}
	return &rateLimiter{now: now, buckets: make(map[string]*bucket), maxBuckets: limit}
}

// allow takes one token from id's bucket.
func (l *rateLimiter) allow(id string, perMinute int) bool {
	ok, _ := l.take(id, perMinute)
	return ok
}

// take takes one token from id's bucket. When there is none it reports the
// whole seconds until the next one at the configured rate, at least 1.
func (l *rateLimiter) take(id string, perMinute int) (bool, time.Duration) {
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
		if l.maxBuckets > 0 && len(l.buckets) >= l.maxBuckets {
			return false, time.Minute
		}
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
		wait := math.Ceil((1 - b.tokens) * 60 / capacity)
		if wait < 1 {
			wait = 1
		}
		return false, time.Duration(wait) * time.Second
	}
	b.tokens--
	return true, 0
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
