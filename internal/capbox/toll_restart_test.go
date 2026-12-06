package capbox

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestUsedQuoteAndTakenScriptRemainConsumedAfterRestart(t *testing.T) {
	h := newHarness(t, Options{TollQuoteTTL: time.Hour})
	view, _ := paidTollQueue(t, h, testOwner(t), tollItem(61), tollItem(62))
	first, err := h.store.Quote(view.ID, "first")
	if err != nil {
		t.Fatal(err)
	}
	req := PaidSendRequest{TxID: testTxID,
		ID: view.ID, QuoteID: first.ID, Body: []byte("once"),
		PaidOutputs: paidTollOutput(first.Script, first.TollSats),
	}
	if _, err := h.store.SendPaid(req); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(h.path, Options{Now: h.clock.Now, TollQuoteTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetSink(h.sink)
	if _, err := reopened.SendPaid(req); !errors.Is(err, ErrQuoteUsed) || h.sink.count() != 1 {
		t.Fatalf("used quote after restart: err=%v delivered=%d", err, h.sink.count())
	}
	second, err := reopened.Quote(view.ID, "second")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first.Script, second.Script) {
		t.Fatal("restart handed out the taken toll script again")
	}
}

func TestTollTakeAndBindingWriteFaultLandsNeitherHalf(t *testing.T) {
	h := newHarness(t, Options{})
	owner := testOwner(t)
	view, pool := paidTollQueue(t, h, owner, tollItem(71))
	injected := errors.New("injected toll batch write failure")
	h.store.pools.writeError = func() error { return injected }
	if _, err := h.store.Quote(view.ID, "fault"); !errors.Is(err, injected) {
		t.Fatalf("quote fault = %v", err)
	}
	h.store.pools.writeError = nil
	if items, err := h.store.countItems(pool); err != nil || items != 1 {
		t.Fatalf("pool after fault: items=%d err=%v", items, err)
	}
	if bindings := countTollBindings(t, h.store); bindings != 0 {
		t.Fatalf("bindings after fault = %d", bindings)
	}
	quote, err := h.store.Quote(view.ID, "retry")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(quote.Script, tollDerived(t, owner, 71)) {
		t.Fatalf("retry script = %x", quote.Script)
	}
	if items, err := h.store.countItems(pool); err != nil || items != 0 {
		t.Fatalf("pool after retry: items=%d err=%v", items, err)
	}
	if !tollBindingExists(t, h.store, view.ID, quote.ID) {
		t.Fatal("retry did not store its binding")
	}
}
