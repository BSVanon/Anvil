package capbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func shareOpts(perOwner int) Options {
	return Options{TollQuoteTTL: time.Minute, TollQuotesPerMinute: 1000, TollQuotesPerIPPerMinute: 1000,
		TollMaxBindingsPerOwner: perOwner}
}

func ownerCount(s *Store, owner string) int {
	s.tolls.countMu.Lock()
	defer s.tolls.countMu.Unlock()
	return s.tolls.owners[owner]
}

// storedOwnerCount counts owner's bindings straight from the stored index,
// independent of the in-memory counts.
func storedOwnerCount(t *testing.T, s *Store, owner string) int {
	t.Helper()
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixTollExpiry)), nil)
	defer iter.Release()
	n := 0
	for iter.Next() {
		queue, quote, ok := splitTollExpiryKey(iter.Key())
		if !ok {
			t.Fatal("bad index key")
		}
		if s.bindingOwner(queue, quote) == owner {
			n++
		}
	}
	return n
}

func assertOwnerCount(t *testing.T, s *Store, owner string, want int) {
	t.Helper()
	if got := ownerCount(s, owner); got != want {
		t.Fatalf("owner count = %d, want %d", got, want)
	}
	if got := storedOwnerCount(t, s, owner); got != want {
		t.Fatalf("stored owner bindings = %d, want %d", got, want)
	}
}

func quoteN(t *testing.T, s *Store, queue, tag string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := s.Quote(queue, fmt.Sprintf("%s%d", tag, i)); err != nil {
			t.Fatalf("quote %s%d: %v", tag, i, err)
		}
	}
}

func items(from, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = tollItem(from + i)
	}
	return out
}

func refusedAtShare(t *testing.T, s *Store, queue, client string) {
	t.Helper()
	_, err := s.Quote(queue, client)
	var limited *QuoteLimitedError
	if !errors.As(err, &limited) || !errors.Is(err, ErrQuoteLimited) || limited.RetryAfter != 60 {
		t.Fatalf("quote past the share: %v", err)
	}
}

func TestOwnerAtShareIsRefusedAndOtherOwnerStillQuotes(t *testing.T) {
	h := newHarness(t, shareOpts(3))
	a, b := testOwner(t), testOwner(t)
	qa, poolA := paidTollQueue(t, h, a, items(100, 6)...)
	qa2, _ := h.create(t, a, QueueOptions{Mode: ptr(ModePaid), TollSats: ptr(uint64(25)), TollPoolID: ptr(poolA)})
	qb, _ := paidTollQueue(t, h, b, items(200, 6)...)
	// A's share is spread over two of A's queues.
	quoteN(t, h.store, qa.ID, "a", 2)
	quoteN(t, h.store, qa2.ID, "a2", 1)
	before, err := h.store.countItems(poolA)
	if err != nil {
		t.Fatal(err)
	}
	refusedAtShare(t, h.store, qa.ID, "over1")
	refusedAtShare(t, h.store, qa2.ID, "over2")
	if after, _ := h.store.countItems(poolA); after != before {
		t.Fatalf("refused quote took a toll item: %d -> %d", before, after)
	}
	assertOwnerCount(t, h.store, a, 3)
	// B is unaffected, and gets its own full share.
	quoteN(t, h.store, qb.ID, "b", 3)
	refusedAtShare(t, h.store, qb.ID, "bover")
	assertOwnerCount(t, h.store, b, 3)
	assertBindingCount(t, h.store, 6)
}

func TestRetiringBindingsFreesOwnerShareExactly(t *testing.T) {
	h := newHarness(t, shareOpts(2))
	a, b := testOwner(t), testOwner(t)
	qa, _ := paidTollQueue(t, h, a, items(300, 8)...)
	qb, _ := paidTollQueue(t, h, b, items(400, 8)...)
	quoteN(t, h.store, qb.ID, "b", 1)

	// Expiry sweep.
	quoteN(t, h.store, qa.ID, "a", 2)
	refusedAtShare(t, h.store, qa.ID, "x")
	h.clock.Advance(3 * time.Minute)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	assertOwnerCount(t, h.store, a, 0)
	assertOwnerCount(t, h.store, b, 0)
	quoteN(t, h.store, qa.ID, "a2", 2)
	assertOwnerCount(t, h.store, a, 2)

	// Revoke (retire) frees the revoked queue's bindings only.
	qa2, _ := h.create(t, a, QueueOptions{Mode: ptr(ModePaid), TollSats: ptr(uint64(25)), TollPoolID: ptr(qa.TollPoolID)})
	h.clock.Advance(3 * time.Minute)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	quoteN(t, h.store, qa.ID, "a3", 1)
	quoteN(t, h.store, qa2.ID, "a4", 1)
	assertOwnerCount(t, h.store, a, 2)
	if err := h.store.Revoke(a, qa.ID); err != nil {
		t.Fatal(err)
	}
	assertOwnerCount(t, h.store, a, 1)
	quoteN(t, h.store, qa2.ID, "a5", 1)
	refusedAtShare(t, h.store, qa2.ID, "y")

	// Purge (record delete) frees the rest.
	rec, ok, err := h.store.getRecord(qa2.ID)
	if err != nil || !ok {
		t.Fatalf("record: %v %v", ok, err)
	}
	if err := h.store.deleteRecord(rec); err != nil {
		t.Fatal(err)
	}
	assertOwnerCount(t, h.store, a, 0)
	assertBindingCount(t, h.store, 0)
}

// The binding race of the node-wide count, per owner: a sweep and a purge
// read the same bindings, and the second write finds them gone.
func TestConcurrentSweepAndPurgeCountOwnerBindingsOnce(t *testing.T) {
	h := newHarness(t, shareOpts(10))
	a, b := testOwner(t), testOwner(t)
	qa, _ := paidTollQueue(t, h, a, items(500, 4)...)
	qb, _ := paidTollQueue(t, h, b, items(600, 4)...)
	quoteN(t, h.store, qa.ID, "a", 2)
	quoteN(t, h.store, qb.ID, "b", 2)

	keys, err := h.store.dueTollIndexKeys(tollDueRange(h.clock.Now().Add(time.Hour).Unix()), tollSweepLimit)
	if err != nil || len(keys) != 4 {
		t.Fatalf("due keys = %d, err %v", len(keys), err)
	}
	purge := new(leveldb.Batch)
	indexed, err := h.store.deleteTollQuotePrefix(purge, qa.ID)
	if err != nil || len(indexed) != 2 {
		t.Fatalf("purge indexed = %d, err %v", len(indexed), err)
	}
	if err := h.store.writeBindingDeletes(tollDueBatch(keys), keys); err != nil {
		t.Fatal(err)
	}
	if err := h.store.writeBindingDeletes(purge, indexed); err != nil {
		t.Fatal(err)
	}
	assertOwnerCount(t, h.store, a, 0)
	assertOwnerCount(t, h.store, b, 0)
	assertBindingCount(t, h.store, 0)
}

func TestRestartRebuildsOwnerCounts(t *testing.T) {
	h := newHarness(t, shareOpts(3))
	a, b := testOwner(t), testOwner(t)
	qa, _ := paidTollQueue(t, h, a, items(700, 6)...)
	qb, _ := paidTollQueue(t, h, b, items(800, 6)...)
	quoteN(t, h.store, qa.ID, "a", 3)
	quoteN(t, h.store, qb.ID, "b", 1)
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(h.path, Options{Now: h.clock.Now, TollQuoteTTL: time.Minute,
		TollQuotesPerMinute: 1000, TollQuotesPerIPPerMinute: 1000, TollMaxBindingsPerOwner: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSink(h.sink)
	assertOwnerCount(t, reopened, a, 3)
	assertOwnerCount(t, reopened, b, 1)
	refusedAtShare(t, reopened, qa.ID, "after")
	quoteN(t, reopened, qb.ID, "b2", 2)
}

// A binding stored without an owner (written before owners were recorded)
// counts against its queue's owner at rebuild and frees from it.
func TestLegacyBindingWithoutOwnerCountsAgainstQueueOwner(t *testing.T) {
	h := newHarness(t, shareOpts(5))
	a := testOwner(t)
	qa, _ := paidTollQueue(t, h, a, items(900, 4)...)
	quote, err := h.store.Quote(qa.ID, "c")
	if err != nil {
		t.Fatal(err)
	}
	key := tollQuoteKey(qa.ID, quote.ID)
	raw, err := h.store.db.Get(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	var binding tollQuoteRecord
	if err := json.Unmarshal(raw, &binding); err != nil || binding.Owner != a {
		t.Fatalf("binding owner = %q, err %v", binding.Owner, err)
	}
	binding.Owner = ""
	raw, _ = json.Marshal(binding)
	if err := h.store.db.Put(key, raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.store.recountTollBindings(); err != nil {
		t.Fatal(err)
	}
	assertOwnerCount(t, h.store, a, 1)
	h.clock.Advance(3 * time.Minute)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	assertOwnerCount(t, h.store, a, 0)
}

func TestNodeWideCapStillAppliesAcrossOwners(t *testing.T) {
	opts := shareOpts(100)
	opts.TollMaxBindings = 3
	h := newHarness(t, opts)
	a, b := testOwner(t), testOwner(t)
	qa, _ := paidTollQueue(t, h, a, items(1000, 4)...)
	qb, _ := paidTollQueue(t, h, b, items(1100, 4)...)
	quoteN(t, h.store, qa.ID, "a", 2)
	quoteN(t, h.store, qb.ID, "b", 1)
	_, err := h.store.Quote(qb.ID, "over")
	var limited *QuoteLimitedError
	if !errors.As(err, &limited) || limited.RetryAfter != 60 {
		t.Fatalf("quote at the node cap: %v", err)
	}
	assertBindingCount(t, h.store, 3)
}

func TestFailedQuoteReleasesOwnerShare(t *testing.T) {
	h := newHarness(t, shareOpts(2))
	a := testOwner(t)
	qa, _ := paidTollQueue(t, h, a)
	for i := 0; i < 5; i++ {
		if _, err := h.store.Quote(qa.ID, fmt.Sprintf("c%d", i)); !errors.Is(err, ErrTollPoolEmpty) {
			t.Fatalf("quote on an empty pool: %v", err)
		}
	}
	assertOwnerCount(t, h.store, a, 0)
}
