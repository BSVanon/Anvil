package txsource

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// countingSpentServer serves body for every request and counts requests.
func countingSpentServer(t *testing.T, body []byte) (string, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &calls
}

// assertGateRefusal checks err is a pacing *GateRefusal (not a daily cap)
// that still matches ErrMiss.
func assertGateRefusal(t *testing.T, err error, wantCap bool) {
	t.Helper()
	var refusal *GateRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("want a *GateRefusal, got %v", err)
	}
	if refusal.DailyCap != wantCap {
		t.Fatalf("refusal DailyCap=%v, want %v (%v)", refusal.DailyCap, wantCap, err)
	}
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("a gate refusal must still match ErrMiss, got %v", err)
	}
}

// TestSpentStatus_SharesFetchRawTxsGate proves SpentStatus is paced by the
// exact same per-provider gate FetchRawTx already uses, for each provider
// — not a second limiter: a cool-down started on that gate refuses both
// calls, and SpentStatus's refusal is a *GateRefusal made before any
// request.
func TestSpentStatus_SharesFetchRawTxsGate(t *testing.T) {
	raw := []byte{0x01, 0x02, 0x03}
	txid := realTxid(raw)
	for _, name := range []string{WhatsOnChain, BananaBlocks, Bitails} {
		t.Run(name, func(t *testing.T) {
			url, calls := countingSpentServer(t, readFixture(t, "bananablocks_spend_unspent.json"))
			p, err := NewProviders([]string{name}, overrideFor(name, url), nil)
			if err != nil {
				t.Fatal(err)
			}
			// The same gate.rateLimited path fetchRaw/fetchProof use on a 429.
			p.clients[0].gate.rateLimited(time.Hour)

			if _, _, err := p.FetchRawTx(context.Background(), txid); err == nil {
				t.Fatal("expected the cooled-down gate to refuse the raw-tx fetch")
			}
			spent, _, _, err := p.SpentStatus(context.Background(), name, spentFixtureUnspentTxid, 0)
			if spent {
				t.Fatal("a refused call must not report a spend")
			}
			assertGateRefusal(t, err, false)
			if n := calls.Load(); n != 0 {
				t.Fatalf("the cooled-down gate must refuse before any HTTP call: %d calls", n)
			}
		})
	}
}

// TestSpentStatus_BitailsDailyCap: Bitails' daily cap counts spent-status
// calls, and once it is spent SpentStatus is refused with a daily-cap
// *GateRefusal and no request — as is WaitSpentStatus, which never waits
// on a cap.
func TestSpentStatus_BitailsDailyCap(t *testing.T) {
	url, calls := countingSpentServer(t, readFixture(t, "bitails_status_unspent.json"))
	p, err := NewProviders([]string{Bitails}, URLOverrides{Bitails: url}, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := p.clients[0].gate
	g.gap = 0
	g.dailyCap = 2
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if spent, _, _, err := p.SpentStatus(ctx, Bitails, spentFixtureUnspentTxid, 0); err != nil || spent {
			t.Fatalf("call %d: spent=%v err=%v, want unspent", i, spent, err)
		}
	}
	_, _, _, err = p.SpentStatus(ctx, Bitails, spentFixtureUnspentTxid, 0)
	assertGateRefusal(t, err, true)

	start := time.Now()
	_, _, _, err = p.WaitSpentStatus(ctx, Bitails, spentFixtureUnspentTxid, 0)
	assertGateRefusal(t, err, true)
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("WaitSpentStatus waited %v on a daily cap; it must refuse at once", waited)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("got %d requests, want exactly the 2 the cap allowed", n)
	}
}

// TestWaitSpentStatus_WaitsOutPacing: where SpentStatus is refused by the
// gate's gap, WaitSpentStatus waits for it, then asks.
func TestWaitSpentStatus_WaitsOutPacing(t *testing.T) {
	url, calls := countingSpentServer(t, readFixture(t, "bananablocks_spend_unspent.json"))
	p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: url}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.clients[0].gate.gap = 150 * time.Millisecond
	ctx := context.Background()
	if _, _, _, err := p.SpentStatus(ctx, BananaBlocks, spentFixtureUnspentTxid, 0); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = p.SpentStatus(ctx, BananaBlocks, spentFixtureUnspentTxid, 0)
	assertGateRefusal(t, err, false)

	start := time.Now()
	spent, _, _, err := p.WaitSpentStatus(ctx, BananaBlocks, spentFixtureUnspentTxid, 0)
	if err != nil || spent {
		t.Fatalf("spent=%v err=%v, want unspent after waiting", spent, err)
	}
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Fatalf("returned after %v; it should have waited out the gap", waited)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("got %d requests, want 2", n)
	}
}

// TestWaitSpentStatus_HonoursCtx: a wait for a cool-down ends with ctx's
// error when ctx ends first, without a request.
func TestWaitSpentStatus_HonoursCtx(t *testing.T) {
	url, calls := countingSpentServer(t, readFixture(t, "bananablocks_spend_unspent.json"))
	p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: url}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.clients[0].gate.rateLimited(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, _, err = p.WaitSpentStatus(ctx, BananaBlocks, spentFixtureUnspentTxid, 0)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want ctx's deadline error", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("returned after %v; ctx ended at 100ms", waited)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("got %d requests, want none", n)
	}
}

// TestSpentStatus_HonoursCtx: a done ctx is refused before the gate or any
// request, and ctx bounds a slow provider's reply.
func TestSpentStatus_HonoursCtx(t *testing.T) {
	t.Run("already done", func(t *testing.T) {
		url, calls := countingSpentServer(t, readFixture(t, "bananablocks_spend_unspent.json"))
		p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: url}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, _, err := p.SpentStatus(ctx, BananaBlocks, spentFixtureUnspentTxid, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want ctx's error", err)
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("got %d requests, want none", n)
		}
		// The refused call reserved nothing: the gate still allows one now.
		if !p.clients[0].gate.allow() {
			t.Fatal("a call refused for a done ctx must not use the gate's slot")
		}
	})
	t.Run("slow provider", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })
		p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: srv.URL}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, _, _, err = p.SpentStatus(ctx, BananaBlocks, spentFixtureUnspentTxid, 0)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want ctx's deadline error", err)
		}
		if waited := time.Since(start); waited > 2*time.Second {
			t.Fatalf("returned after %v; ctx ended at 150ms", waited)
		}
	})
}

// TestSpentStatus_UnknownProviderAndBadTxid: a provider not in the order,
// or a malformed txid, is a plain miss, never an answer.
func TestSpentStatus_UnknownProviderAndBadTxid(t *testing.T) {
	url, calls := countingSpentServer(t, readFixture(t, "bananablocks_spend_unspent.json"))
	p, err := NewProviders([]string{BananaBlocks}, URLOverrides{BananaBlocks: url}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, _, err := p.SpentStatus(ctx, WhatsOnChain, spentFixtureUnspentTxid, 0); !errors.Is(err, ErrMiss) {
		t.Fatalf("unconfigured provider: got %v, want ErrMiss", err)
	}
	_, _, _, err = p.SpentStatus(ctx, BananaBlocks, "XYZ", 0)
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("bad txid: got %v, want ErrMiss", err)
	}
	var refusal *GateRefusal
	if errors.As(err, &refusal) {
		t.Fatal("a malformed txid is not a gate refusal")
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("got %d requests, want none", n)
	}
	if got := p.Names(); len(got) != 1 || got[0] != BananaBlocks {
		t.Fatalf("Names() = %v", got)
	}
}
