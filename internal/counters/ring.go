package counters

import "time"

// Hourly buckets live in a ring of tagged atomic words per family. A word
// packs the hour (24 bits, so it also tells a stale bucket from the one the
// slot holds now) over the count (40 bits, saturating). The ring is larger
// than the history, so the slot of an hour is free by the time it is reused.
const (
	ringSize  = 64
	countBits = 40
	countMax  = 1<<countBits - 1
	hourMask  = 1<<24 - 1
)

func tagOf(h int64) uint64 { return uint64(h) & hourMask }

// addAt adds n to the bucket of hour h, lock-free.
func (c *Counter) addAt(h int64, n uint64) {
	s := &c.ring[uint64(h)%ringSize]
	tag := tagOf(h)
	for {
		old := s.Load()
		var count uint64
		if old>>countBits == tag {
			count = old & countMax
		}
		count += n
		if count > countMax {
			count = countMax
		}
		if s.CompareAndSwap(old, tag<<countBits|count) {
			return
		}
	}
}

// at is the bucket of hour h, 0 when the slot holds another hour.
func (c *Counter) at(h int64) uint64 {
	v := c.ring[uint64(h)%ringSize].Load()
	if v>>countBits != tagOf(h) {
		return 0
	}
	return v & countMax
}

// sumHours adds the buckets of hours in [from, to].
func (c *Counter) sumHours(from, to int64) uint64 {
	var sum uint64
	for h := from; h <= to; h++ {
		sum += c.at(h)
	}
	return sum
}

// absorb adds stored state to the counter. reg.mu is held. Hours inside
// the history window go to their bucket; hours ahead of the clock wait in
// c.future until the clock reaches them; older hours are not loaded (and
// are not deleted from disk either).
func (c *Counter) absorb(total uint64, hours map[int64]uint64, curHour int64) {
	c.total.Add(total)
	for h, v := range hours {
		switch {
		case h > curHour:
			if c.future == nil {
				c.future = map[int64]uint64{}
			}
			c.future[h] += v
			c.fut.Add(v)
			c.reg.hasFut.Store(true)
		case h >= curHour-HistoryHours:
			c.addAt(h, v)
		}
	}
}

// settle moves stored future hours into their buckets once the clock has
// reached them. The flusher and the views call it; Add never does.
func (r *Registry) settle() {
	if !r.hasFut.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.curHour.Load()
	left := false
	for _, c := range r.families {
		for h, v := range c.future {
			if h <= cur {
				c.addAt(h, v)
				c.fut.Add(^(v - 1)) // subtract v
				delete(c.future, h)
			}
		}
		left = left || len(c.future) > 0
	}
	r.hasFut.Store(left)
}

// current is the hour the views and the flusher work from.
func (r *Registry) current() int64 {
	r.hour()
	r.settle()
	return r.curHour.Load()
}

func hourStart(h int64) string { return time.Unix(h*3600, 0).UTC().Format(time.RFC3339) }
