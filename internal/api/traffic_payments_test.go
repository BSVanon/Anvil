package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
)

func paidNow() uint64 { return counters.Default.Operator().Families[counters.PaidRequests].Total }

func earnedNow(method string) uint64 {
	return counters.Default.Operator().Earnings[method].Total
}

// serveDirect sends a GET carrying a direct payment through the gate.
func serveDirect(pg *PaymentGate, payment string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/data?topic=a", nil)
	req.Host = "localhost"
	req.Header.Set(HeaderBSVPayment, payment)
	w := httptest.NewRecorder()
	pg.Middleware(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })(w, req)
	return w
}

// A direct payment counts once, with the SUM of the outputs paying the node's
// script; an app's share is no earning; a refused payment and a replay count
// nothing.
func TestDirectPaymentsCountOnceWithTheSumPaidToTheNode(t *testing.T) {
	node := testPayeeScript(t)
	pg := NewPaymentGate(PaymentGateConfig{PriceSats: 100, PayeeScriptHex: node, ARCClient: mockARCServer(t)})

	// Refused: it pays the node less than the price.
	paid, earned := paidNow(), earnedNow("direct")
	if w := serveDirect(pg, signedEFPaying(t, paidOut{node, 40})); w.Code != http.StatusPaymentRequired {
		t.Fatalf("an underpaying payment answered %d, want 402", w.Code)
	}
	if paidNow() != paid || earnedNow("direct") != earned {
		t.Fatal("a refused payment was counted")
	}

	// Accepted: two outputs to the node (100 + 30, one output covers the price) and one to an app (500).
	pay := signedEFPaying(t, paidOut{node, 100}, paidOut{node, 30}, paidOut{otherAppScript(), 500})
	if w := serveDirect(pg, pay); w.Code != http.StatusOK {
		t.Fatalf("a covering payment answered %d: %s", w.Code, w.Body.String())
	}
	if got := paidNow() - paid; got != 1 {
		t.Fatalf("an accepted payment counted %d paid requests, want 1", got)
	}
	if got := earnedNow("direct") - earned; got != 130 {
		t.Fatalf("earnings rose %d, want 130 (the sum paid to the node, not the app's 500, not the largest output)", got)
	}

	// Replayed: the same payment again buys nothing and counts nothing.
	if w := serveDirect(pg, pay); w.Code == http.StatusOK {
		t.Fatal("a replayed payment was served")
	}
	if paidNow()-paid != 1 || earnedNow("direct")-earned != 130 {
		t.Fatal("a replayed payment was counted")
	}
}

// A BRC-121 payment counts once, at the node wallet's record, with its node
// coverage: the retry of a recorded payment counts nothing, a refused one
// counts nothing, and a payment kept for the sweep is counted once when the
// sweep records it, never again when the client retries.
func TestBRC121PaymentsCountOnceAtTheDurableRecord(t *testing.T) {
	f := newBRC121Fix(t, 100)

	// Accepted on the request path.
	paid, earned := paidNow(), earnedNow("brc121")
	h := f.payment(t, 100, brc121Pay{})
	if w := f.serve(brc121Path, "10.0.0.1:1", h); w.Code != http.StatusOK {
		t.Fatalf("a covering payment answered %d: %s", w.Code, w.Body.String())
	}
	if paidNow()-paid != 1 || earnedNow("brc121")-earned != 100 {
		t.Fatalf("an accepted payment counted paid=%d earned=%d, want 1 and 100", paidNow()-paid, earnedNow("brc121")-earned)
	}
	// The same payment again is a replay and counts nothing.
	if w := f.serve(brc121Path, "10.0.0.1:1", h); w.Code == http.StatusOK {
		t.Fatal("a replayed payment was served")
	}
	if paidNow()-paid != 1 || earnedNow("brc121")-earned != 100 {
		t.Fatal("a replayed payment was counted")
	}

	// Refused by the network: nothing counts.
	paid, earned = paidNow(), earnedNow("brc121")
	f.arc.answer("REJECTED", 465)
	if w := f.serve(brc121Path, "10.0.0.2:1", f.payment(t, 100, brc121Pay{})); w.Code == http.StatusOK {
		t.Fatal("a payment the network refused was served")
	}
	f.arc.answer("SEEN_ON_NETWORK", 0)
	if paidNow() != paid || earnedNow("brc121") != earned {
		t.Fatal("a refused payment was counted")
	}

	// Kept for the sweep, then recorded by it with no client retry: once.
	paid, earned = paidNow(), earnedNow("brc121")
	f.pg.brc121.beforeRecord = func() error { return errors.New("keep for sweep") }
	kept := f.payment(t, 100, brc121Pay{})
	if w := f.serve(brc121Path, "10.0.0.3:1", kept); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the payment was not kept: %d", w.Code)
	}
	if paidNow() != paid {
		t.Fatal("a payment kept but not recorded was counted")
	}
	f.pg.brc121.beforeRecord = nil
	f.now = f.now.Add(2 * time.Minute)
	f.pg.sweepBRC121(context.Background())
	if paidNow()-paid != 1 || earnedNow("brc121")-earned != 100 {
		t.Fatalf("the sweep counted paid=%d earned=%d, want 1 and 100", paidNow()-paid, earnedNow("brc121")-earned)
	}
	// A client retry after the sweep, and a second sweep, count nothing more.
	f.serve(brc121Path, "10.0.0.3:1", kept)
	f.pg.sweepBRC121(context.Background())
	if paidNow()-paid != 1 || earnedNow("brc121")-earned != 100 {
		t.Fatalf("a retry or second sweep changed the count: paid=%d earned=%d", paidNow()-paid, earnedNow("brc121")-earned)
	}
}

// A payment the sweep finds already in the node wallet was counted when it
// was recorded, and one the wallet cannot be asked about is not counted
// either: an undercount after an error is allowed, a double count never.
func TestBRC121SweepDoesNotCountWhatTheWalletHoldsOrCannotSay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *brc121Fix, txid string)
	}{
		{"held by the wallet", func(f *brc121Fix, txid string) {
			f.wallet.mu.Lock()
			f.wallet.held[txid] = true
			f.wallet.mu.Unlock()
		}},
		{"wallet lookup fails", func(f *brc121Fix, _ string) { f.wallet.listErr = errors.New("storage unavailable") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBRC121Fix(t, 100)
			f.pg.brc121.beforeRecord = func() error { return errors.New("keep for sweep") }
			h := f.payment(t, 100, brc121Pay{})
			if w := f.serve(brc121Path, "10.0.0.9:1", h); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("the payment was not kept: %d", w.Code)
			}
			p := &brc121Payment{}
			if err := p.readBRC121BEEF(h[headerBRC121Beef], 100); err != nil {
				t.Fatal(err)
			}
			tc.setup(f, p.txid.String())
			f.pg.brc121.beforeRecord = nil
			paid, earned := paidNow(), earnedNow("brc121")
			f.now = f.now.Add(2 * time.Minute)
			f.pg.sweepBRC121(context.Background())
			if f.pg.brc121.journal.has(p.txid.String()) {
				t.Fatal("the sweep did not record and clear the payment")
			}
			if paidNow() != paid || earnedNow("brc121") != earned {
				t.Fatalf("the sweep counted paid=%d earned=%d, want 0 and 0", paidNow()-paid, earnedNow("brc121")-earned)
			}
		})
	}
}
