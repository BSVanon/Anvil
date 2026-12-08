package wallet

import (
	"sync"
	"time"
)

// Per-key backoff after an evidence fault: a probe, a spend check or a proof
// fetch that failed is not asked again until its hold ends. The backfill
// also holds rows whose outcome cannot change soon (reconcile_backfill.go).
const (
	reconcileBackoffBase  = 2 * time.Minute
	reconcileBackoffMax   = 2 * time.Hour
	reconcileBackoffLimit = 4096
)

// reconcileBackoff is the hold table, at most reconcileBackoffLimit keys.
// A hold is kept under one key per subject: a generation-scoped hold (the
// backfill's unproven hold, scoped to the dead-record generation) is
// replaced in place by a newer generation's, so a new dead record leaves no
// stale holds behind. A hold the table has no room for, even after expired
// and stale ones are dropped, is not stored: it is counted (dropped) and the
// fault behind it still reads as a fault this cycle.
type reconcileBackoff struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]reconcileHold
	gen     uint64 // the newest generation a scoped hold was stored at
	dropped uint64 // holds not stored for want of room
}

type reconcileHold struct {
	until    time.Time
	failures int
	scoped   bool
	gen      uint64
}

func newReconcileBackoff() *reconcileBackoff {
	return &reconcileBackoff{now: time.Now, entries: make(map[string]reconcileHold)}
}

func (b *reconcileBackoff) held(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	hold, ok := b.entries[key]
	return ok && !hold.scoped && b.now().Before(hold.until)
}

// heldGen reports whether key holds a live hold of generation gen.
func (b *reconcileBackoff) heldGen(key string, gen uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	hold, ok := b.entries[key]
	return ok && hold.scoped && hold.gen == gen && b.now().Before(hold.until)
}

// fail starts or doubles key's hold, and reports whether it was stored.
func (b *reconcileBackoff) fail(key string) bool {
	return b.store(key, false, 0)
}

// failGen starts or doubles key's hold of generation gen; a hold of an
// older generation under key starts over. It reports whether it was stored.
func (b *reconcileBackoff) failGen(key string, gen uint64) bool {
	return b.store(key, true, gen)
}

func (b *reconcileBackoff) store(key string, scoped bool, gen uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if scoped {
		b.gen = max(b.gen, gen)
	}
	hold, ok := b.entries[key]
	if ok && (hold.scoped != scoped || hold.gen != gen) {
		hold = reconcileHold{}
	}
	if !ok && len(b.entries) >= reconcileBackoffLimit {
		for k, h := range b.entries {
			if !now.Before(h.until) || h.scoped && h.gen < b.gen {
				delete(b.entries, k)
			}
		}
		if len(b.entries) >= reconcileBackoffLimit {
			b.dropped++
			return false
		}
	}
	wait := reconcileBackoffBase << min(hold.failures, 6)
	b.entries[key] = reconcileHold{until: now.Add(min(wait, reconcileBackoffMax)), failures: hold.failures + 1,
		scoped: scoped, gen: gen}
	return true
}

func (b *reconcileBackoff) clear(key string) {
	b.mu.Lock()
	delete(b.entries, key)
	b.mu.Unlock()
}

// droppedCount is the number of holds not stored so far.
func (b *reconcileBackoff) droppedCount() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}
