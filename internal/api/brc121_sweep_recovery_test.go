package api

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestBRC121SweepExpiresJournalWithFullReplaySet(t *testing.T) {
	f := newBRC121Fix(t, 100)
	f.pg.replays = newPaymentReplaySet(time.Hour, 1, f.pg.brc121.now)
	f.arc.answer("STORED", 0)
	keep := f.payment(t, 100, brc121Pay{})
	const addr = "192.0.2.1:1"
	if w := f.serve(brc121Path, addr, keep); w.Code != http.StatusServiceUnavailable || codeOf(t, w) != codeBRC121PaymentKept {
		t.Fatalf("pending payment = %d %s", w.Code, w.Body.String())
	}
	f.arc.answer("SEEN_ON_NETWORK", 0)
	if w := f.serve(brc121Path, addr, f.payment(t, 100, brc121Pay{})); w.Code != http.StatusOK {
		t.Fatalf("filling payment = %d %s", w.Code, w.Body.String())
	}
	f.now = f.now.Add(brc121JournalTTL + time.Second)
	if f.pg.replays.ready() || f.journaled() != 1 {
		t.Fatal("expected full replay set with one kept payment")
	}
	f.pg.sweepBRC121(context.Background())
	if internalizes, _ := f.wallet.recorded(); f.journaled() != 0 || f.pg.replays.ready() || internalizes != 1 {
		t.Fatal("expired payment survived, altered replay capacity, or was recorded")
	}
}

func TestBRC121SweepPreservesRetryThroughFinalMillisecond(t *testing.T) {
	f := newBRC121Fix(t, 100)
	start := f.now.Truncate(time.Second)
	f.now = start.Add(900 * time.Millisecond)
	headers := f.payer.pay(t, f.server(), 100, f.now.Add(brc121Window), brc121Pay{})
	var services atomic.Int32
	service := func(w http.ResponseWriter, _ *http.Request) {
		services.Add(1)
		w.WriteHeader(http.StatusOK)
	}
	f.arc.answer("STORED", 0)
	if w := f.serveWith(headers, service); w.Code != http.StatusServiceUnavailable || codeOf(t, w) != codeBRC121PaymentKept {
		t.Fatalf("pending payment = %d %s", w.Code, w.Body.String())
	}
	f.arc.answer("SEEN_ON_NETWORK", 0)
	f.now = start.Add(time.Minute)
	f.pg.sweepBRC121(context.Background())
	f.now = f.now.Add(900*time.Millisecond + 999*time.Microsecond)
	f.pg.sweepBRC121(context.Background())
	if f.journaled() != 1 || services.Load() != 0 {
		t.Fatal("the sweep consumed an interrupted payment before the retry window closed")
	}
	if w := f.serveWith(headers, service); w.Code != http.StatusOK {
		t.Fatalf("identical retry = %d %s", w.Code, w.Body.String())
	}
	w := f.serveWith(headers, service)
	if w.Code != http.StatusPaymentRequired || codeOf(t, w) != codeBRC121Replayed || services.Load() != 1 {
		t.Fatalf("second retry = %d %s, services = %d", w.Code, w.Body.String(), services.Load())
	}
}
