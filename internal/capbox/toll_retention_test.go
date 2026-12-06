package capbox

import (
	"errors"
	"testing"
	"time"
)

// reopenHarness closes h's store and opens it again at the same path and
// clock, so the startup sweep runs.
func reopenHarness(t *testing.T, h *harness, opts Options) {
	t.Helper()
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	opts.Now = h.clock.Now
	reopened, err := Open(h.path, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSink(h.sink)
	h.store = reopened
}

func TestExpiredQuoteJustAfterExpiryAnswersExpired(t *testing.T) {
	h := newHarness(t, Options{})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(1))
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	req := PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: quote.ID, Body: []byte("late"),
		PaidOutputs: paidTollOutput(quote.Script, quote.TollSats),
	}
	h.clock.Advance(DefaultTollQuoteTTL + time.Second)
	if _, err := h.store.SendPaid(req); !errors.Is(err, ErrQuoteExpired) || h.sink.count() != 0 {
		t.Fatalf("just after expiry: err=%v delivered=%d", err, h.sink.count())
	}
	// Still kept one second before expiry plus one TTL, also after a restart.
	h.clock.Advance(DefaultTollQuoteTTL - 2*time.Second)
	reopenHarness(t, h, Options{})
	if _, err := h.store.SendPaid(req); !errors.Is(err, ErrQuoteExpired) || h.sink.count() != 0 {
		t.Fatalf("before expiry plus one TTL: err=%v delivered=%d", err, h.sink.count())
	}
	// From expiry plus one TTL the quote is unknown, whether or not a sweep
	// has deleted it yet.
	h.clock.Advance(time.Second)
	if _, err := h.store.SendPaid(req); !errors.Is(err, ErrQuoteInvalid) || h.sink.count() != 0 {
		t.Fatalf("at expiry plus one TTL: err=%v delivered=%d", err, h.sink.count())
	}
}

func TestUsedQuotePresentedAgainAnswersUsedAlsoAfterRestart(t *testing.T) {
	h := newHarness(t, Options{})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(1), tollItem(2))
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	req := PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: quote.ID, Body: []byte("once"),
		PaidOutputs: paidTollOutput(quote.Script, quote.TollSats),
	}
	if _, err := h.store.SendPaid(req); err != nil {
		t.Fatal(err)
	}
	// A later quote on the same queue prunes nothing still kept.
	h.clock.Advance(2 * time.Minute)
	if _, err := h.store.Quote(view.ID, "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SendPaid(req); !errors.Is(err, ErrQuoteUsed) || h.sink.count() != 1 {
		t.Fatalf("used quote again: err=%v delivered=%d", err, h.sink.count())
	}
	reopenHarness(t, h, Options{})
	if _, err := h.store.SendPaid(req); !errors.Is(err, ErrQuoteUsed) || h.sink.count() != 1 {
		t.Fatalf("used quote after restart: err=%v delivered=%d", err, h.sink.count())
	}
	// Past its expiry but within one more TTL, the used answer stands.
	h.clock.Advance(DefaultTollQuoteTTL)
	reopenHarness(t, h, Options{})
	if _, err := h.store.SendPaid(req); !errors.Is(err, ErrQuoteUsed) || h.sink.count() != 1 {
		t.Fatalf("used quote after expiry and restart: err=%v delivered=%d", err, h.sink.count())
	}
}

func TestBindingDeletedAtExpiryPlusTTLOnRestart(t *testing.T) {
	h := newHarness(t, Options{})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(1), tollItem(2))
	used, err := h.store.Quote(view.ID, "used")
	if err != nil {
		t.Fatal(err)
	}
	unused, err := h.store.Quote(view.ID, "unused")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SendPaid(PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: used.ID, Body: []byte("once"),
		PaidOutputs: paidTollOutput(used.Script, used.TollSats),
	}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2*DefaultTollQuoteTTL - time.Second)
	reopenHarness(t, h, Options{})
	for _, id := range []string{used.ID, unused.ID} {
		if !tollBindingExists(t, h.store, view.ID, id) {
			t.Fatalf("startup sweep deleted binding %s before expiry plus one TTL", id)
		}
	}
	h.clock.Advance(time.Second)
	reopenHarness(t, h, Options{})
	for _, id := range []string{used.ID, unused.ID} {
		if tollBindingExists(t, h.store, view.ID, id) {
			t.Fatalf("startup sweep kept binding %s at expiry plus one TTL", id)
		}
	}
}

func TestPeriodicSweepKeepsBindingUntilExpiryPlusTTL(t *testing.T) {
	h := newHarness(t, Options{})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(1))
	quote, err := h.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2*DefaultTollQuoteTTL - time.Second)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	if !tollBindingExists(t, h.store, view.ID, quote.ID) {
		t.Fatal("periodic sweep deleted a binding before expiry plus one TTL")
	}
	h.clock.Advance(tollSweepInterval)
	if err := h.store.sweepTollQuotes(false); err != nil {
		t.Fatal(err)
	}
	if tollBindingExists(t, h.store, view.ID, quote.ID) {
		t.Fatal("periodic sweep kept a binding past expiry plus one TTL")
	}
}
