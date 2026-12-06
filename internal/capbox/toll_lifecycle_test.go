package capbox

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
)

func tollBindingExists(t *testing.T, store *Store, queue, quote string) bool {
	t.Helper()
	ok, err := store.db.Has(tollQuoteKey(queue, quote), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestTollBindingsDeletedOnRevokePurgeAndRestart(t *testing.T) {
	t.Run("revoke", func(t *testing.T) {
		h := newHarness(t, Options{})
		owner := testOwner(t)
		view, _ := paidTollQueue(t, h, owner, tollItem(41))
		quote, err := h.store.Quote(view.ID, "payer")
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.Revoke(owner, view.ID); err != nil {
			t.Fatal(err)
		}
		if tollBindingExists(t, h.store, view.ID, quote.ID) {
			t.Fatal("revoked queue retained its toll binding")
		}
	})

	t.Run("purge", func(t *testing.T) {
		h := newHarness(t, Options{})
		owner := testOwner(t)
		expires := h.clock.Now().Add(time.Second).Unix()
		view, _, err := h.store.Create(owner, QueueOptions{Mode: ptr(ModePaid), ExpiresAt: &expires})
		if err != nil {
			t.Fatal(err)
		}
		quote, err := h.store.Quote(view.ID, "payer")
		if err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(2 * time.Second)
		if _, err := h.store.List(owner); err != nil {
			t.Fatal(err)
		}
		if tollBindingExists(t, h.store, view.ID, quote.ID) {
			t.Fatal("purged queue retained its toll binding")
		}
	})

	t.Run("restart", func(t *testing.T) {
		h := newHarness(t, Options{TollQuoteTTL: time.Second})
		view, _, err := h.store.Create(testOwner(t), QueueOptions{Mode: ptr(ModePaid)})
		if err != nil {
			t.Fatal(err)
		}
		quote, err := h.store.Quote(view.ID, "payer")
		if err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(2 * time.Second)
		if err := h.store.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := Open(h.path, Options{Now: h.clock.Now, TollQuoteTTL: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		if tollBindingExists(t, reopened, view.ID, quote.ID) {
			t.Fatal("startup sweep retained an expired toll binding")
		}
	})
}

func TestTollSweepCleansLiveQueueWithoutNewQuote(t *testing.T) {
	h := newHarness(t, Options{TollQuoteTTL: time.Second})
	view, _, err := h.store.Create(testOwner(t), QueueOptions{Mode: ptr(ModePaid)})
	if err != nil {
		t.Fatal(err)
	}
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Minute)
	if mode := h.store.QueueMode(view.ID); mode != ModePaid {
		t.Fatalf("queue mode = %q", mode)
	}
	if tollBindingExists(t, h.store, view.ID, quote.ID) {
		t.Fatal("live queue retained an expired binding without another quote")
	}
}

func TestTollSweepPassIsBounded(t *testing.T) {
	h := newHarness(t, Options{})
	batch := new(leveldb.Batch)
	// Retired bindings: past their expiry plus one quote TTL (tollQuoteRetired).
	expires := h.clock.Now().Add(-DefaultTollQuoteTTL - time.Second).Unix()
	retire := expires + int64(DefaultTollQuoteTTL.Seconds())
	raw, err := json.Marshal(tollQuoteRecord{ExpiresAt: expires, RetireAt: retire})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < tollSweepLimit+1; i++ {
		queue, quote := fmt.Sprintf("%032x", i), fmt.Sprintf("%032x", i)
		batch.Put(tollQuoteKey(queue, quote), raw)
		batch.Put(tollExpiryKey(retire, queue, quote), nil)
	}
	if err := h.store.db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	if err := h.store.countTollBindings(); err != nil {
		t.Fatal(err)
	}
	// A pass past its budget stops after the batch it is on.
	h.store.testSweepBudget = time.Nanosecond
	h.clock.Advance(time.Minute)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	if got := countTollBindings(t, h.store); got != 1 {
		t.Fatalf("bindings after one bounded pass = %d, want 1", got)
	}
	h.clock.Advance(time.Minute)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	if got := countTollBindings(t, h.store); got != 0 {
		t.Fatalf("bindings after second pass = %d, want 0", got)
	}
}

func countTollBindings(t *testing.T, store *Store) int {
	t.Helper()
	iter := store.db.NewIterator(nil, nil)
	defer iter.Release()
	count := 0
	for iter.Next() {
		if len(iter.Key()) >= len(prefixTollQuote) && string(iter.Key()[:len(prefixTollQuote)]) == prefixTollQuote {
			count++
		}
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return count
}
