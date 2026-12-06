package capbox

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb/util"
)

func countIndexKeys(t *testing.T, store *Store) int {
	t.Helper()
	iter := store.db.NewIterator(util.BytesPrefix([]byte(prefixTollExpiry)), nil)
	defer iter.Release()
	n := 0
	for iter.Next() {
		n++
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return n
}

// assertBindingCount checks the store's count, the binding keys and the
// expiry-index keys all agree on want.
func assertBindingCount(t *testing.T, store *Store, want int) {
	t.Helper()
	if got := store.tollBindingCount(); got != want {
		t.Fatalf("counted bindings = %d, want %d", got, want)
	}
	if got := countTollBindings(t, store); got != want {
		t.Fatalf("stored bindings = %d, want %d", got, want)
	}
	if got := countIndexKeys(t, store); got != want {
		t.Fatalf("expiry-index keys = %d, want %d", got, want)
	}
}

// TestQuoteFloodLeavesOnlyRetainedBindings is the review's case: at the
// maximum quote limits, 129 one-off quotes a minute (each on its own queue,
// so no per-queue cleanup helps) for three minutes, with the shortest quote
// lifetime. Once a minute has passed after the last, only bindings inside
// their retention may remain.
func TestQuoteFloodLeavesOnlyRetainedBindings(t *testing.T) {
	h := newHarness(t, Options{
		TollQuoteTTL: time.Second, TollQuotesPerMinute: 6000, TollQuotesPerIPPerMinute: 6000,
		MaxBoxesPerOwner: 200,
	})
	owner := testOwner(t)
	queues := make([]string, 129)
	for i := range queues {
		view, _ := h.create(t, owner, QueueOptions{Mode: ptr(ModePaid)})
		queues[i] = view.ID
	}
	for minute := 0; minute < 3; minute++ {
		for i, id := range queues {
			if _, err := h.store.Quote(id, fmt.Sprintf("client-%d-%d", minute, i)); err != nil {
				t.Fatal(err)
			}
		}
		h.clock.Advance(time.Minute)
	}
	// One more quote runs the pass that is due.
	if _, err := h.store.Quote(queues[0], "last"); err != nil {
		t.Fatal(err)
	}
	assertBindingCount(t, h.store, 1)
}

func TestQuoteAtBindingCapRefusesBeforeTakingAnItem(t *testing.T) {
	h := newHarness(t, Options{TollMaxBindings: 3, TollQuoteTTL: 10 * time.Second})
	owner := testOwner(t)
	view, pool := paidTollQueue(t, h, owner, tollItem(1), tollItem(2), tollItem(3), tollItem(4), tollItem(5))
	for i := 0; i < 3; i++ {
		if _, err := h.store.Quote(view.ID, fmt.Sprintf("c%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := h.store.Quote(view.ID, "over")
	var limited *QuoteLimitedError
	if !errors.As(err, &limited) || !errors.Is(err, ErrQuoteLimited) || limited.RetryAfter != 60 {
		t.Fatalf("quote at the cap: %v", err)
	}
	if items, err := h.store.countItems(pool); err != nil || items != 2 {
		t.Fatalf("pool after refused quote: items=%d err=%v", items, err)
	}
	assertBindingCount(t, h.store, 3)
	// Once the bindings are retired and swept, quotes work again.
	h.clock.Advance(time.Minute)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	assertBindingCount(t, h.store, 0)
	if _, err := h.store.Quote(view.ID, "after"); err != nil {
		t.Fatalf("quote after sweep: %v", err)
	}
}

func TestFailedQuoteReleasesItsBindingSlot(t *testing.T) {
	h := newHarness(t, Options{TollMaxBindings: 2})
	view, _ := paidTollQueue(t, h, testOwner(t))
	for i := 0; i < 5; i++ {
		if _, err := h.store.Quote(view.ID, fmt.Sprintf("c%d", i)); !errors.Is(err, ErrTollPoolEmpty) {
			t.Fatalf("quote on an empty pool: %v", err)
		}
	}
	assertBindingCount(t, h.store, 0)
}

func TestBindingCountStaysExactAcrossRestartRevokeAndPurge(t *testing.T) {
	h := newHarness(t, Options{TollQuoteTTL: time.Hour, TollQuotesPerMinute: 100, MaxBoxesPerOwner: 10})
	owner := testOwner(t)
	revoked, _ := h.create(t, owner, QueueOptions{Mode: ptr(ModePaid)})
	expiring, _ := h.create(t, owner, QueueOptions{
		Mode: ptr(ModePaid), ExpiresAt: ptr(h.clock.Now().Add(time.Minute).Unix()),
	})
	kept, _ := h.create(t, owner, QueueOptions{Mode: ptr(ModePaid)})
	for _, id := range []string{revoked.ID, revoked.ID, expiring.ID, expiring.ID, expiring.ID, kept.ID} {
		if _, err := h.store.Quote(id, "payer-"+time.Now().String()); err != nil {
			t.Fatal(err)
		}
	}
	assertBindingCount(t, h.store, 6)

	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(h.path, Options{Now: h.clock.Now, TollQuoteTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSink(h.sink)
	h.store = reopened
	assertBindingCount(t, h.store, 6)

	if err := h.store.Revoke(owner, revoked.ID); err != nil {
		t.Fatal(err)
	}
	assertBindingCount(t, h.store, 4)

	// The expiring queue lapses; creating a queue purges it with its bindings.
	h.clock.Advance(2 * time.Minute)
	h.create(t, owner, QueueOptions{})
	assertBindingCount(t, h.store, 1)
}

func TestStartupSweepFailureIsLoggedAndTheNodeOpens(t *testing.T) {
	h := newHarness(t, Options{})
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	store, err := Open(h.path, Options{Now: h.clock.Now, testSweepError: func() error {
		calls++
		return errors.New("injected sweep write failure")
	}})
	if err != nil {
		t.Fatalf("open with a failing startup sweep: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if calls != 1 {
		t.Fatalf("startup sweep ran %d times", calls)
	}
	if store.tollSweepLast.IsZero() {
		t.Fatal("the failed pass time was not recorded")
	}
	// The store works, and is not retried on every call.
	h.store = store
	store.SetSink(h.sink)
	if _, _, err := store.Create(testOwner(t), QueueOptions{}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("a failed pass was retried at once: %d calls", calls)
	}
}
