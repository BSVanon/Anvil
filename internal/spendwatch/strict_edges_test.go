package spendwatch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func TestStrictKeepsTheFirstRefusal(t *testing.T) {
	_, other := spenders()
	// A spend by another tx refuses the coin; BananaBlocks' later short hold
	// is not waited for, and must not turn the refusal into one for every coin.
	h, w, _, coin := strictFixture(t, nil, defaultOrder...)
	h.set(txsource.WhatsOnChain, answerSpentBy(other))
	h.hold(txsource.BananaBlocks, 1, "1")
	start := time.Now()
	ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, "")
	if ok || refusal != (StrictRefusal{Reason: StatusSpent, Provider: txsource.WhatsOnChain}) {
		t.Fatalf("spent then held gave %t, %+v; want the spend", ok, refusal)
	}
	if refusal.EveryCoin() {
		t.Fatal("a spend of this coin was reported as a refusal for every coin")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond || h.requests(txsource.BananaBlocks) != 1 {
		t.Fatalf("check took %v and sent BananaBlocks %d requests after it had refused", elapsed, h.requests(txsource.BananaBlocks))
	}

	// The other order: a hold first, then a spend, keeps the hold.
	h, w, _, coin = strictFixture(t, nil, defaultOrder...)
	h.hold(txsource.WhatsOnChain, 1, "3600")
	h.set(txsource.BananaBlocks, answerSpentBy(other))
	if ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, ""); ok ||
		refusal != (StrictRefusal{Reason: ReasonRateLimited, Provider: txsource.WhatsOnChain}) {
		t.Fatalf("held then spent gave %t, %+v; want the hold", ok, refusal)
	}
}

func TestStrictDoesNotWaitForAHoldEndingAfterTheDeadline(t *testing.T) {
	// Five seconds is well inside the default one-minute bound, but past the
	// caller's two-second deadline.
	h, w, _, coin := strictFixture(t, nil, defaultOrder...)
	h.hold(txsource.WhatsOnChain, 1, "5")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start := time.Now()
	ok, refusal := w.CheckUnspentEverywhereDetailed(ctx, coin, "")
	if ok || refusal != (StrictRefusal{Reason: ReasonRateLimited, Provider: txsource.WhatsOnChain}) {
		t.Fatalf("a hold past the deadline gave %t, %+v", ok, refusal)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("check waited %v for a hold it cannot outlast", elapsed)
	}
	if got := h.requests(txsource.WhatsOnChain); got != 1 {
		t.Fatalf("WhatsOnChain received %d requests, want 1", got)
	}
}

// deadlineTransport answers every request as WhatsOnChain's "unspent" 404
// and records the deadline of each request's context.
type deadlineTransport struct {
	mu        sync.Mutex
	deadlines []time.Time
	bounded   []bool
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline, ok := r.Context().Deadline()
	d.mu.Lock()
	d.deadlines, d.bounded = append(d.deadlines, deadline), append(d.bounded, ok)
	d.mu.Unlock()
	return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{"error":"not found"}`)), Request: r}, nil
}

func TestStrictWithoutDeadlineGetsTimeForTwoCooldowns(t *testing.T) {
	coin := strings.Repeat("ab", 32) + ".0"
	seen := &deadlineTransport{}
	w := New(Config{RequestGap: time.Nanosecond, WoCBase: "http://woc.invalid", HTTPClient: &http.Client{Transport: seen}})
	start := time.Now()
	if ok, refusal := w.CheckUnspentEverywhereDetailed(context.Background(), coin, ""); !ok {
		t.Fatalf("an unspent answer refused: %+v", refusal)
	}
	if len(seen.deadlines) != 1 || !seen.bounded[0] {
		t.Fatalf("the provider saw %d requests, bounded %v; want one with a deadline", len(seen.deadlines), seen.bounded)
	}
	// Room for two default one-minute cool-downs, which v3.10.2's 30 s did
	// not have, and no more than those plus that limit for the requests.
	limit := seen.deadlines[0].Sub(start)
	if limit <= 2*time.Minute || limit > 2*time.Minute+checkWithoutDeadlineTimeout+time.Second {
		t.Fatalf("a check with no deadline ran under %v", limit)
	}

	callerDeadline := time.Now().Add(3 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), callerDeadline)
	defer cancel()
	if ok, _ := w.CheckUnspentEverywhereDetailed(ctx, coin, ""); !ok || len(seen.deadlines) != 2 || !seen.deadlines[1].Equal(callerDeadline) {
		t.Fatalf("with the caller's deadline the provider saw %v, want %v", seen.deadlines, callerDeadline)
	}
}

func TestStrictRefusalsWithoutAnAnswer(t *testing.T) {
	_, w, _, coin := strictFixture(t, nil, defaultOrder...)
	if ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), "not-an-outpoint", ""); ok ||
		refusal != (StrictRefusal{Reason: StatusUnknown}) {
		t.Fatalf("a malformed outpoint gave %t, %+v", ok, refusal)
	}
	w.names = nil
	if ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, ""); ok ||
		refusal != (StrictRefusal{Reason: ReasonNotEnoughProviders}) || !refusal.EveryCoin() {
		t.Fatalf("no providers gave %t, %+v", ok, refusal)
	}
}

func TestStrictRetrySetsAsideOnlyTheDocumentedUnknown(t *testing.T) {
	spender, _ := spenders()
	for _, c := range []struct {
		name, body string
		want       bool
	}{
		{"documented unknown", `{"txid":"%s","index":%d,"status":"unknown"}`, true},
		{"no status", `{"txid":"%s","index":%d}`, false},
		{"unexpected status", `{"txid":"%s","index":%d,"status":"pruned"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Both providers that can name a spend answer unspent.
			h, w, _, coin := strictFixture(t, nil, defaultOrder...)
			h.set(txsource.Bitails, func(_, txid string, vout uint32) (int, string) {
				return http.StatusOK, fmt.Sprintf(c.body, txid, vout)
			})
			ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, spender)
			if ok != c.want {
				t.Fatalf("the retry question gave %t (%+v), want %t", ok, refusal, c.want)
			}
			if !ok && (refusal.Reason != StatusUnknown || refusal.Provider != txsource.Bitails || refusal.EveryCoin()) {
				t.Fatalf("refusal %+v, want Bitails' unusable reply", refusal)
			}
			if ok, _ := w.CheckUnspentEverywhereDetailed(t.Context(), coin, ""); ok {
				t.Fatal("the fresh question passed without Bitails' unspent")
			}
		})
	}
}

// After a refusal about this coin (WhatsOnChain's 400), a later answer that
// would refuse every coin now makes the refusal EveryCoin; the first reason
// and provider stay.
func TestStrictCarriesAnOutageBehindAPerCoinRefusal(t *testing.T) {
	for _, c := range []struct {
		name   string
		setup  func(*heldStub, *txsource.Providers, string)
		every  bool
		within time.Duration
	}{
		{"no outage", func(*heldStub, *txsource.Providers, string) {}, false, 0},
		{"5xx", func(h *heldStub, _ *txsource.Providers, _ string) {
			h.set(txsource.BananaBlocks, answerStatus(http.StatusServiceUnavailable))
		}, true, 0},
		{"daily cap", func(_ *heldStub, p *txsource.Providers, coin string) {
			id, _, _ := strings.Cut(coin, ".")
			for i := 0; i < 1000; i++ {
				if _, _, _, err := p.SpentStatus(context.Background(), txsource.Bitails, id, 0); err != nil {
					panic(err)
				}
			}
		}, true, 0},
		{"hold past the deadline", func(h *heldStub, _ *txsource.Providers, _ string) {
			h.hold(txsource.BananaBlocks, 1, "5")
		}, true, 2 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			policies := txsource.Policies{txsource.Bitails: {RatePerSec: 1e6, Burst: 1000}}
			h, w, p, coin := strictFixture(t, policies, defaultOrder...)
			h.set(txsource.WhatsOnChain, answerStatus(http.StatusBadRequest))
			c.setup(h, p, coin)
			ctx := t.Context()
			if c.within > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, c.within)
				defer cancel()
			}
			start := time.Now()
			ok, refusal := w.CheckUnspentEverywhereDetailed(ctx, coin, "")
			if ok || refusal.Reason != StatusUnknown || refusal.Provider != txsource.WhatsOnChain || refusal.EveryCoin() != c.every {
				t.Fatalf("got %t, %+v (every coin %t); want WhatsOnChain's unknown, every coin %t", ok, refusal, refusal.EveryCoin(), c.every)
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("check waited %v", elapsed)
			}
		})
	}
}
