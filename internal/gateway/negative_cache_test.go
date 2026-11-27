package gateway

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeInscriptionFetcher is a contentFetcher whose answer for each
// outpoint a test sets explicitly, counting every call it receives. Its
// body defaults to a plain "ok" with nothing for scanScope to follow;
// setHTML gives an outpoint a body of its own, such as one referencing
// another outpoint.
type fakeInscriptionFetcher struct {
	mu    sync.Mutex
	fail  map[string]bool
	body  map[string]string
	calls map[string]int
}

func newFakeInscriptionFetcher() *fakeInscriptionFetcher {
	return &fakeInscriptionFetcher{fail: map[string]bool{}, body: map[string]string{}, calls: map[string]int{}}
}

func (f *fakeInscriptionFetcher) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	op := txid + "_" + strconv.Itoa(vout)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[op]++
	if f.fail[op] {
		return nil, "", errors.New("fake fetch failure")
	}
	body, ok := f.body[op]
	if !ok {
		body = "ok"
	}
	return []byte(body), "text/html", nil
}

func (f *fakeInscriptionFetcher) setFail(outpoint string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[outpoint] = fail
}

func (f *fakeInscriptionFetcher) setHTML(outpoint, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body[outpoint] = body
}

func (f *fakeInscriptionFetcher) callsFor(outpoint string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[outpoint]
}

// A fetch that keeps failing is suppressed — the fake is never called a
// second time — until its TTL passes, after which the same outpoint
// reaches the fake again.
func TestNegativeCachingFetcher_ExpiryEndsSuppression(t *testing.T) {
	inner := newFakeInscriptionFetcher()
	op := testOutpoint(1, 0)
	inner.setFail(op, true)
	clock := &testClock{t: time.Now()}
	nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: map[string]time.Time{}}
	txid, vout, ok := splitOutpoint(op)
	if !ok {
		t.Fatalf("test outpoint %s did not split", op)
	}

	if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil {
		t.Fatal("want the fake's own failure on the first call, got none")
	}
	if _, _, err := nf.Inscription(context.Background(), txid, vout); !errors.Is(err, errOutpointRecentlyFailed) {
		t.Fatalf("want suppressed within the TTL, got %v", err)
	}
	if calls := inner.callsFor(op); calls != 1 {
		t.Fatalf("the fake was called %d times, want exactly 1 — the suppressed call must not reach it", calls)
	}

	clock.add(scopeFailedFetchTTL + time.Second)
	if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil {
		t.Fatal("want the fake's failure again now that the window passed, got none")
	}
	if calls := inner.callsFor(op); calls != 2 {
		t.Fatalf("the fake was called %d times once the TTL had passed, want 2", calls)
	}
}

// An already-expired entry, once its own outpoint is looked up again, is
// removed rather than left in the cache.
func TestNegativeCachingFetcher_ExpiredEntryIsDeletedOnLookup(t *testing.T) {
	inner := newFakeInscriptionFetcher()
	op := testOutpoint(1, 0)
	clock := &testClock{t: time.Now()}
	nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: map[string]time.Time{
		op: clock.Now().Add(-time.Second), // seeded already expired
	}}
	txid, vout, ok := splitOutpoint(op)
	if !ok {
		t.Fatalf("test outpoint %s did not split", op)
	}

	data, _, err := nf.Inscription(context.Background(), txid, vout)
	if err != nil || string(data) != "ok" {
		t.Fatalf("got (%q, %v), want the fake's success — the stale entry must not go on suppressing it", data, err)
	}
	nf.mu.Lock()
	_, kept := nf.failed[op]
	count := len(nf.failed)
	nf.mu.Unlock()
	if kept {
		t.Fatal("the already-expired entry was not deleted")
	}
	if count != 0 {
		t.Fatalf("cache holds %d entries, want 0", count)
	}
}

// A successful retry removes the outpoint's failure at once, rather than
// wait for it to expire or be evicted.
func TestNegativeCachingFetcher_SuccessDeletesTheEntry(t *testing.T) {
	inner := newFakeInscriptionFetcher()
	op := testOutpoint(1, 0)
	inner.setFail(op, true)
	clock := &testClock{t: time.Now()}
	nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: map[string]time.Time{}}
	txid, vout, ok := splitOutpoint(op)
	if !ok {
		t.Fatalf("test outpoint %s did not split", op)
	}

	if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil {
		t.Fatal("want the fake's own failure, got none")
	}
	clock.add(scopeFailedFetchTTL + time.Second) // past the window, so this retry is not itself suppressed
	inner.setFail(op, false)

	data, _, err := nf.Inscription(context.Background(), txid, vout)
	if err != nil || string(data) != "ok" {
		t.Fatalf("retry: got (%q, %v), want success", data, err)
	}
	nf.mu.Lock()
	_, kept := nf.failed[op]
	nf.mu.Unlock()
	if kept {
		t.Fatal("a successful retry's entry was not deleted")
	}
}

// The cache never holds more than its cap: once full, the entry nearest
// to expiring (the one recorded first, since every entry shares the same
// TTL offset) is evicted before a new failure is added.
func TestNegativeCachingFetcher_CapEvictsTheSoonestToExpire(t *testing.T) {
	inner := newFakeInscriptionFetcher()
	clock := &testClock{t: time.Now()}
	nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: map[string]time.Time{}}

	ops := make([]string, scopeFailedFetchCap)
	for i := range ops {
		ops[i] = testOutpoint(1000+i, 0)
		inner.setFail(ops[i], true)
		txid, vout, ok := splitOutpoint(ops[i])
		if !ok {
			t.Fatalf("test outpoint %s did not split", ops[i])
		}
		if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil {
			t.Fatalf("want the fake's failure for entry %d, got none", i)
		}
		clock.add(time.Millisecond) // each entry's expiry strictly increases, so the oldest is unambiguous
	}
	nf.mu.Lock()
	count := len(nf.failed)
	nf.mu.Unlock()
	if count != scopeFailedFetchCap {
		t.Fatalf("cache holds %d entries before the cap is reached, want %d", count, scopeFailedFetchCap)
	}

	extra := testOutpoint(1, 0)
	inner.setFail(extra, true)
	txid, vout, ok := splitOutpoint(extra)
	if !ok {
		t.Fatalf("test outpoint %s did not split", extra)
	}
	if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil {
		t.Fatal("want the fake's failure for the entry past the cap, got none")
	}

	nf.mu.Lock()
	_, oldestKept := nf.failed[ops[0]]
	_, nextOldestKept := nf.failed[ops[1]]
	_, extraKept := nf.failed[extra]
	count = len(nf.failed)
	nf.mu.Unlock()
	if count != scopeFailedFetchCap {
		t.Fatalf("cache holds %d entries past the cap, want it to stay at %d", count, scopeFailedFetchCap)
	}
	if oldestKept {
		t.Fatal("the entry nearest to expiring (recorded first, expiring soonest) was not evicted")
	}
	if !nextOldestKept {
		t.Fatal("eviction took more than the single oldest entry")
	}
	if !extraKept {
		t.Fatal("the new entry that triggered eviction is missing")
	}
}

// forgetOutpoints drops exactly the outpoints it is given, leaving any
// other failing outpoint alone.
func TestNegativeCachingFetcher_ForgetOutpointsDropsOnlyThoseNamed(t *testing.T) {
	inner := newFakeInscriptionFetcher()
	a, b, c := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0)
	clock := &testClock{t: time.Now()}
	nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: map[string]time.Time{
		a: clock.Now().Add(scopeFailedFetchTTL),
		b: clock.Now().Add(scopeFailedFetchTTL),
		c: clock.Now().Add(scopeFailedFetchTTL),
	}}

	nf.forgetOutpoints([]string{a, b})

	nf.mu.Lock()
	_, aKept := nf.failed[a]
	_, bKept := nf.failed[b]
	_, cKept := nf.failed[c]
	nf.mu.Unlock()
	if aKept || bKept {
		t.Fatal("a named outpoint was not forgotten")
	}
	if !cKept {
		t.Fatal("an outpoint not named was forgotten too")
	}

	nf.forgetOutpoints(nil) // must not panic or touch anything
	nf.mu.Lock()
	_, cStillKept := nf.failed[c]
	nf.mu.Unlock()
	if !cStillKept {
		t.Fatal("forgetOutpoints(nil) touched an unrelated entry")
	}
}

// scopeCache.forget removes an origin's cached scan AND forwards that
// scan's outpoints to the negative-fetch cache, so a rolled-back or
// removed origin's failures do not outlive it (see
// internal/gateway/scope_index_build.go's forget, which this backs).
func TestScopeCache_ForgetAlsoForgetsTheNegativeCache(t *testing.T) {
	inner := newFakeInscriptionFetcher()
	origin, broken := testOutpoint(1, 0), testOutpoint(2, 0)
	inner.setHTML(origin, ref(broken))
	inner.setFail(broken, true)
	c := newScopeCache(inner)

	result := c.scope(context.Background(), origin, origin)
	if result == nil || !result.has(broken) {
		t.Fatalf("scope() did not reach broken: %+v", result)
	}
	neg, ok := c.content.(*negativeCachingFetcher)
	if !ok {
		t.Fatalf("scopeCache.content is %T, want *negativeCachingFetcher", c.content)
	}
	// The scan's own failed fetch of broken (referenced by origin, so
	// still in scope per scanScope, but never successfully fetched)
	// should already have recorded it here, with no separate seeding.
	neg.mu.Lock()
	_, recorded := neg.failed[broken]
	neg.mu.Unlock()
	if !recorded {
		t.Fatal("the scan's failed fetch of broken was not recorded in the negative-fetch cache")
	}

	c.forget(origin)

	c.mu.Lock()
	_, kept := c.keyOf[origin]
	c.mu.Unlock()
	if kept {
		t.Fatal("forget did not drop the origin's scope cache entry")
	}
	neg.mu.Lock()
	_, brokenKept := neg.failed[broken]
	neg.mu.Unlock()
	if brokenKept {
		t.Fatal("forget did not forward the origin's outpoints to the negative-fetch cache")
	}
}

// slowFailFetcher fails every fetch only once the clock has moved past the
// TTL, as a fetch whose sources are slow to give up does.
type slowFailFetcher struct {
	clock *testClock
	calls int
}

func (f *slowFailFetcher) Inscription(context.Context, string, int) ([]byte, string, error) {
	f.calls++
	f.clock.add(scopeFailedFetchTTL + time.Second)
	return nil, "", errors.New("slow failure")
}

// A fetch that takes longer than the TTL to fail is still held off for the
// whole TTL after it fails: the TTL runs from the failure, not from when
// the fetch began.
func TestNegativeCachingFetcher_SlowFailureIsStillHeldOff(t *testing.T) {
	clock := &testClock{t: time.Now()}
	inner := &slowFailFetcher{clock: clock}
	nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: map[string]time.Time{}}
	txid, vout, _ := splitOutpoint(testOutpoint(1, 0))
	if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil || errors.Is(err, errOutpointRecentlyFailed) {
		t.Fatalf("want the slow fetch's own failure, got %v", err)
	}
	if _, _, err := nf.Inscription(context.Background(), txid, vout); !errors.Is(err, errOutpointRecentlyFailed) {
		t.Fatalf("want the retry held off, got %v", err)
	}
	if inner.calls != 1 {
		t.Fatalf("the slow failure was fetched %d times, want 1", inner.calls)
	}
}

// At the cap with every entry due to expire at the same moment, the one
// evicted is the smallest outpoint, whatever order the map ranges in.
func TestNegativeCachingFetcher_CapEvictionBreaksTiesBySmallestOutpoint(t *testing.T) {
	for run := 0; run < 5; run++ {
		inner := newFakeInscriptionFetcher()
		clock := &testClock{t: time.Now()}
		nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: make(map[string]time.Time, scopeFailedFetchCap)}
		expires := clock.Now().Add(scopeFailedFetchTTL)
		smallest := ""
		for i := 0; i < scopeFailedFetchCap; i++ {
			op := testOutpoint(1000+i, 0)
			nf.failed[op] = expires
			if smallest == "" || op < smallest {
				smallest = op
			}
		}
		extra := testOutpoint(1, 0)
		inner.setFail(extra, true)
		txid, vout, _ := splitOutpoint(extra)
		if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil {
			t.Fatal("want the fake's failure for the entry past the cap, got none")
		}
		nf.mu.Lock()
		_, smallestKept := nf.failed[smallest]
		count := len(nf.failed)
		nf.mu.Unlock()
		if count != scopeFailedFetchCap {
			t.Fatalf("run %d: cache holds %d entries past the cap, want %d", run, count, scopeFailedFetchCap)
		}
		if smallestKept {
			t.Fatalf("run %d: a tie at the cap did not evict the smallest outpoint", run)
		}
	}
}

// At the cap, every entry already past its TTL is dropped before a new
// failure is added, not just one, and no entry still within its TTL is.
func TestNegativeCachingFetcher_CapDropsEveryExpiredEntryFirst(t *testing.T) {
	inner := newFakeInscriptionFetcher()
	clock := &testClock{t: time.Now()}
	nf := &negativeCachingFetcher{inner: inner, now: clock.Now, failed: make(map[string]time.Time, scopeFailedFetchCap)}
	var live []string
	for i := 0; i < scopeFailedFetchCap; i++ {
		op := testOutpoint(1000+i, 0)
		if i%1000 == 0 {
			nf.failed[op] = clock.Now().Add(time.Second) // still within its TTL
			live = append(live, op)
		} else {
			nf.failed[op] = clock.Now() // due now: past its TTL
		}
	}
	extra := testOutpoint(1, 0)
	inner.setFail(extra, true)
	txid, vout, _ := splitOutpoint(extra)
	if _, _, err := nf.Inscription(context.Background(), txid, vout); err == nil {
		t.Fatal("want the fake's failure for the entry past the cap, got none")
	}
	nf.mu.Lock()
	defer nf.mu.Unlock()
	if len(nf.failed) != len(live)+1 {
		t.Fatalf("cache holds %d entries after making room, want %d: the live ones and the new one", len(nf.failed), len(live)+1)
	}
	for _, op := range live {
		if _, ok := nf.failed[op]; !ok {
			t.Fatalf("entry %s, still within its TTL, was dropped", op)
		}
	}
	if _, ok := nf.failed[extra]; !ok {
		t.Fatal("the new failure is missing")
	}
}
