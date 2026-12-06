package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// A payment whose journal delete failed (503) was recorded by the wallet but
// not counted; the retry that serves it counts it once, and a fresh served
// payment still counts once.
func TestBRC121PaymentServedOnRecoveryRetryCountsOnce(t *testing.T) {
	f := newBRC121Fix(t, 100)
	paid, earned := paidNow(), earnedNow("brc121")
	f.pg.brc121.removeJournalEntry = func(string) (bool, error) { return false, errors.New("injected delete failure") }
	h := f.payment(t, 100, brc121Pay{})
	if w := f.serve(brc121Path, "10.0.0.1:1", h); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed-delete payment = %d %s", w.Code, w.Body.String())
	}
	if paidNow() != paid || earnedNow("brc121") != earned {
		t.Fatal("a payment refused for its failed delete was counted")
	}
	f.pg.brc121.removeJournalEntry = nil
	if w := f.serve(brc121Path, "10.0.0.1:1", h); w.Code != http.StatusOK {
		t.Fatalf("recovery retry = %d %s", w.Code, w.Body.String())
	}
	if paidNow()-paid != 1 || earnedNow("brc121")-earned != 100 {
		t.Fatalf("the recovery retry counted paid=%d earned=%d, want 1 and 100", paidNow()-paid, earnedNow("brc121")-earned)
	}
	// A replay of it, and a sweep, count nothing more.
	if w := f.serve(brc121Path, "10.0.0.1:1", h); w.Code == http.StatusOK {
		t.Fatal("a replayed payment was served")
	}
	f.pg.sweepBRC121(context.Background())
	if paidNow()-paid != 1 || earnedNow("brc121")-earned != 100 {
		t.Fatalf("a replay or sweep changed the count: paid=%d earned=%d", paidNow()-paid, earnedNow("brc121")-earned)
	}
	// A fresh served payment still counts once.
	if w := f.serve(brc121Path, "10.0.0.2:1", f.payment(t, 100, brc121Pay{})); w.Code != http.StatusOK {
		t.Fatalf("fresh payment = %d %s", w.Code, w.Body.String())
	}
	if paidNow()-paid != 2 || earnedNow("brc121")-earned != 200 {
		t.Fatalf("a fresh payment counted paid=%d earned=%d, want 2 and 200 in all", paidNow()-paid, earnedNow("brc121")-earned)
	}
}
