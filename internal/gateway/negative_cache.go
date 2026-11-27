package gateway

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"
)

// scopeFailedFetchCap bounds the negative-fetch cache's size: once it
// holds this many entries, every entry already past its TTL is dropped,
// or, if none is, the one nearest to expiring is evicted, before a new
// failure is recorded — so a flood of distinct failing outpoints cannot
// grow it forever. See negativeCachingFetcher.record.
const scopeFailedFetchCap = 10_000

// errOutpointRecentlyFailed is returned in place of a real fetch error
// when negativeCachingFetcher short-circuits a known-recently-failing
// outpoint. scanScope treats it exactly like any other fetch error — the
// node stays in scope (it WAS referenced) but isn't expanded further, and
// the result is marked incomplete — so nothing else needs to know this
// cache exists.
var errOutpointRecentlyFailed = errors.New("outpoint fetch failed recently; still within its negative-cache window")

// negativeCachingFetcher wraps a contentFetcher with the per-outpoint
// half of the amplification bound: a fetch that failed within
// the last scopeFailedFetchTTL is not retried at all — it's reported as
// still failing without ever reaching inner — because a persistently
// failing reference's fetch failures otherwise compound across every
// scan that reaches it, including one for a completely different site's
// origin that happens to reference the same outpoint. The failed map is
// shared across every scan scopeCache runs (constructed once, in
// newScopeCache), not scoped to one (origin, latestOutpoint) key — two
// different sites referencing the same broken outpoint share one
// suppressed fetch, not two independent ones.
//
// It is a real bounded cache, not just a growing map: an entry past its
// TTL, which runs from when the failure was seen, stops being honored and
// is deleted the next time its own outpoint is looked up (Inscription); a
// successful retry deletes it at once regardless of its TTL; record drops
// every expired entry, or else evicts the one nearest to expiring, before
// adding a new one once the cache is at scopeFailedFetchCap; and
// forgetOutpoints lets scopeCache drop a removed or rolled-back origin's
// entries by name, rather than wait for them to expire or be evicted on
// their own.
type negativeCachingFetcher struct {
	inner contentFetcher
	now   func() time.Time

	mu     sync.Mutex
	failed map[string]time.Time // outpoint -> when its negative cache expires
}

func (f *negativeCachingFetcher) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	outpoint := txid + "_" + strconv.Itoa(vout)
	now := f.now()

	f.mu.Lock()
	expires, failing := f.failed[outpoint]
	if failing && !now.Before(expires) {
		delete(f.failed, outpoint) // past its TTL: stop holding it
		failing = false
	}
	f.mu.Unlock()
	if failing {
		return nil, "", errOutpointRecentlyFailed
	}

	data, contentType, err := f.inner.Inscription(ctx, txid, vout)
	if err != nil {
		// The TTL runs from when the failure is seen, not from when the
		// fetch began, so a fetch that is slow to fail is still held off.
		f.record(outpoint, f.now())
		return nil, "", err
	}
	f.mu.Lock()
	delete(f.failed, outpoint) // a retry succeeded: stop suppressing it
	f.mu.Unlock()
	return data, contentType, nil
}

// record adds outpoint's failure, due to expire scopeFailedFetchTTL from
// now. Once the cache already holds scopeFailedFetchCap entries, it makes
// room first: every entry already past its TTL is dropped, and if none
// was, the one nearest to expiring is evicted, the smallest outpoint
// among equals, so which one goes does not depend on map order. Every
// entry shares the same TTL offset from when it was recorded, so the
// smallest expires is always the oldest, needing no separate
// insertion-order structure to track age (which would itself grow
// without bound as entries came and went).
func (f *negativeCachingFetcher) record(outpoint string, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.failed[outpoint]; !exists && len(f.failed) >= scopeFailedFetchCap {
		var oldest string
		var oldestExpires time.Time
		found := false
		for op, expires := range f.failed {
			if !now.Before(expires) {
				delete(f.failed, op) // past its TTL: deleting during range is safe
				continue
			}
			if !found || expires.Before(oldestExpires) || (expires.Equal(oldestExpires) && op < oldest) {
				oldest, oldestExpires, found = op, expires, true
			}
		}
		if found && len(f.failed) >= scopeFailedFetchCap {
			delete(f.failed, oldest)
		}
	}
	f.failed[outpoint] = now.Add(scopeFailedFetchTTL)
}

// forgetOutpoints drops outpoints from the negative-fetch cache.
// scopeCache.forget calls this with an origin's last scanned scope when
// it forgets that origin, so a removed or rolled-back origin's failures
// do not outlive it. An outpoint another origin's scope also references
// is forgotten too — this cache has no per-origin attribution to check
// against — costing that other origin at most one premature retry.
func (f *negativeCachingFetcher) forgetOutpoints(outpoints []string) {
	if len(outpoints) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, op := range outpoints {
		delete(f.failed, op)
	}
}
