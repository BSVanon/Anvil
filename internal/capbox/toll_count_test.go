package capbox

import (
	"errors"
	"testing"
	"time"
)

// A count that cannot be read at open leaves the node open and refusing new
// quotes; the next successful recount restores them with the real count.
func TestOpenWithUncountableIndexRefusesQuotesUntilRecount(t *testing.T) {
	h := newHarness(t, Options{TollQuoteTTL: time.Minute, TollQuotesPerMinute: 100})
	owner := testOwner(t)
	view, _ := paidTollQueue(t, h, owner, tollItem(1), tollItem(2), tollItem(3))
	if _, err := h.store.Quote(view.ID, "a"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	broken := true
	store, err := Open(h.path, Options{Now: h.clock.Now, TollQuoteTTL: time.Minute, TollQuotesPerMinute: 100,
		TollMaxBindings: 5, testCountError: func() error {
			if broken {
				return errors.New("injected count fault")
			}
			return nil
		}})
	if err != nil {
		t.Fatalf("open with an uncountable index: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetSink(h.sink)
	if got := store.tollBindingCount(); got != 5 {
		t.Fatalf("count while unknown = %d, want the cap 5", got)
	}
	var limited *QuoteLimitedError
	if _, err := store.Quote(view.ID, "b"); !errors.As(err, &limited) {
		t.Fatalf("quote while the count is unknown: %v", err)
	}
	// A failed recount keeps refusing; it does not fail the request.
	h.clock.Advance(tollSweepInterval + time.Second)
	if _, err := store.Quote(view.ID, "b"); !errors.As(err, &limited) {
		t.Fatalf("quote after a failed recount: %v", err)
	}
	broken = false
	h.clock.Advance(tollSweepInterval + time.Second)
	if _, err := store.Quote(view.ID, "c"); err != nil {
		t.Fatalf("quote after a successful recount: %v", err)
	}
	if got, idx := store.tollBindingCount(), countIndexKeys(t, store); got != idx {
		t.Fatalf("count %d, index keys %d", got, idx)
	}
}
