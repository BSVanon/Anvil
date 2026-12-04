package relay

import (
	"sync"
	"time"
)

// windowCounter is a small in-memory sliding-window counter. It keeps only
// timestamps still inside its window and returns the time until its oldest
// counted request falls out.
type windowCounter struct {
	mu        sync.Mutex
	now       func() time.Time
	window    time.Duration
	buckets   map[string][]time.Time
	lastSweep time.Time
}

func newWindowCounter(now func() time.Time, window time.Duration) *windowCounter {
	return &windowCounter{now: now, window: window, buckets: make(map[string][]time.Time)}
}

func (c *windowCounter) take(key string, limit int) (bool, time.Duration) {
	if limit < 1 {
		limit = 1
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweep(now)
	bucket := c.prune(key, now)
	if len(bucket) >= limit {
		return false, retryAfter(now, bucket[0], c.window)
	}
	c.buckets[key] = append(bucket, now)
	return true, 0
}

// reserve takes one slot and returns a function that removes this reservation.
// Discarding the function commits the slot until it ages out of the window.
func (c *windowCounter) reserve(key string, limit int) (func(), bool, time.Duration) {
	if limit < 1 {
		limit = 1
	}
	now := c.now()
	c.mu.Lock()
	c.sweep(now)
	bucket := c.prune(key, now)
	if len(bucket) >= limit {
		wait := retryAfter(now, bucket[0], c.window)
		c.mu.Unlock()
		return nil, false, wait
	}
	c.buckets[key] = append(bucket, now)
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			bucket := c.buckets[key]
			for i, stamp := range bucket {
				if stamp.Equal(now) {
					bucket = append(bucket[:i], bucket[i+1:]...)
					break
				}
			}
			if len(bucket) == 0 {
				delete(c.buckets, key)
			} else {
				c.buckets[key] = bucket
			}
		})
	}, true, 0
}

// undo removes the last stamp for key. Admit holds its own admission lock, so
// no competing host take can observe the provisional slot.
func (c *windowCounter) undo(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	bucket := c.buckets[key]
	if len(bucket) == 0 {
		return
	}
	bucket = bucket[:len(bucket)-1]
	if len(bucket) == 0 {
		delete(c.buckets, key)
		return
	}
	c.buckets[key] = bucket
}

// sweep removes expired keys at most once a minute. take calls it while
// holding the counter lock, avoiding a background goroutine and bounding
// memory even for keys that are never seen again.
func (c *windowCounter) sweep(now time.Time) {
	if !c.lastSweep.IsZero() && now.Sub(c.lastSweep) < time.Minute {
		return
	}
	for key := range c.buckets {
		c.prune(key, now)
	}
	c.lastSweep = now
}

func (c *windowCounter) prune(key string, now time.Time) []time.Time {
	bucket := c.buckets[key]
	cutoff := now.Add(-c.window)
	first := 0
	for first < len(bucket) && !bucket[first].After(cutoff) {
		first++
	}
	bucket = bucket[first:]
	if len(bucket) == 0 {
		delete(c.buckets, key)
	} else {
		c.buckets[key] = bucket
	}
	return bucket
}

func retryAfter(now, oldest time.Time, window time.Duration) time.Duration {
	wait := oldest.Add(window).Sub(now)
	if wait < time.Second {
		return time.Second
	}
	return wait
}

// allowances keeps the three hourly counters behind one lock, so a refusal
// by one bucket never spends a slot in either of the other two.
type allowances struct{ counter *windowCounter }

func newAllowances(now func() time.Time) *allowances {
	return &allowances{counter: newWindowCounter(now, time.Hour)}
}

func (a *allowances) take(address, identity string, addressLimit, identityLimit, nodeLimit int) (bool, time.Duration) {
	for _, limit := range []*int{&addressLimit, &identityLimit, &nodeLimit} {
		if *limit < 1 {
			*limit = 1
		}
	}
	now := a.counter.now()
	a.counter.mu.Lock()
	defer a.counter.mu.Unlock()
	a.counter.sweep(now)
	keys := []struct {
		key   string
		limit int
	}{{"address:" + address, addressLimit}, {"identity:" + identity, identityLimit}, {"node", nodeLimit}}
	for _, entry := range keys {
		bucket := a.counter.prune(entry.key, now)
		if len(bucket) >= entry.limit {
			return false, retryAfter(now, bucket[0], a.counter.window)
		}
	}
	for _, entry := range keys {
		a.counter.buckets[entry.key] = append(a.counter.buckets[entry.key], now)
	}
	return true, 0
}
