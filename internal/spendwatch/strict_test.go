package spendwatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
)

func TestFreshUnspentRequiresEveryProvider(t *testing.T) {
	source, _, _ := genuineSpend()
	coin := source.TxID().String() + ".0"
	order := []string{txsource.Bitails, txsource.WhatsOnChain, txsource.BananaBlocks}
	stub := newProviderStub(t)
	for _, name := range order {
		stub.set(name, answerUnspent)
	}
	w := New(Config{RequestGap: time.Nanosecond, Providers: stub.providers(t, order...)})
	if !w.CheckUnspentEverywhere(t.Context(), coin, "") {
		t.Fatal("all providers answered unspent")
	}
	stub.set(order[0], answerStatus(http.StatusServiceUnavailable))
	if w.CheckUnspentEverywhere(t.Context(), coin, "") {
		t.Fatal("two unspent answers masked an unresolved provider")
	}
	for _, name := range order {
		if got := stub.count(name); got != 2 {
			t.Errorf("%s received %d fresh calls, expected two", name, got)
		}
	}
}

// defaultOrder is [providers].order's default (internal/config/providers.go).
var defaultOrder = []string{txsource.WhatsOnChain, txsource.BananaBlocks, txsource.Bitails}

// heldStub is providerStub behind a server that answers a provider's first
// held[provider] requests 429 with Retry-After retryAfter[provider]; a
// negative count holds every request. calls counts every request.
type heldStub struct {
	*providerStub
	srv        *httptest.Server
	mu         sync.Mutex
	held       map[string]int
	retryAfter map[string]string
	calls      map[string]int
}

func newHeldStub(t *testing.T) *heldStub {
	t.Helper()
	h := &heldStub{providerStub: newProviderStub(t), held: map[string]int{}, retryAfter: map[string]string{}, calls: map[string]int{}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provider, _, _ := strings.Cut(strings.Trim(r.URL.Path, "/"), "/")
		h.mu.Lock()
		h.calls[provider]++
		hold := h.held[provider] != 0
		if h.held[provider] > 0 {
			h.held[provider]--
		}
		retryAfter := h.retryAfter[provider]
		h.mu.Unlock()
		if hold {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		h.serve(w, r)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *heldStub) hold(provider string, n int, retryAfter string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held[provider], h.retryAfter[provider] = n, retryAfter
}

func (h *heldStub) requests(provider string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[provider]
}

func (h *heldStub) providers(t *testing.T, policies txsource.Policies, order ...string) *txsource.Providers {
	t.Helper()
	p, err := txsource.NewProvidersWithPolicies(order, txsource.URLOverrides{
		WhatsOnChain: h.srv.URL + "/" + txsource.WhatsOnChain,
		BananaBlocks: h.srv.URL + "/" + txsource.BananaBlocks,
		Bitails:      h.srv.URL + "/" + txsource.Bitails,
	}, nil, policies)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// strictFixture is a strict check over heldStub with every provider unspent.
func strictFixture(t *testing.T, policies txsource.Policies, order ...string) (*heldStub, *Watcher, *txsource.Providers, string) {
	t.Helper()
	source, _, src := genuineSpend()
	other := spendOf(source.TxID(), script.Script{})
	other.LockTime = 7
	src.txs[other.TxID().String()] = other
	h := newHeldStub(t)
	for _, name := range order {
		h.set(name, answerUnspent)
	}
	p := h.providers(t, policies, order...)
	w := New(Config{RequestGap: time.Nanosecond, Providers: p, Verifier: ScriptVerifier(src)})
	return h, w, p, source.TxID().String() + ".0"
}

// spenders are genuineSpend's spender and another genuine spend of the
// same output.
func spenders() (string, string) {
	source, spend, _ := genuineSpend()
	other := spendOf(source.TxID(), script.Script{})
	other.LockTime = 7
	return spend.TxID().String(), other.TxID().String()
}

func TestStrictWaitsOutShortHoldStartedByItsRequest(t *testing.T) {
	h, w, _, coin := strictFixture(t, nil, defaultOrder...)
	h.hold(txsource.WhatsOnChain, 1, "1")
	start := time.Now()
	ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, "")
	if !ok {
		t.Fatalf("a one-second hold refused the coin: %+v", refusal)
	}
	if got := h.requests(txsource.WhatsOnChain); got != 2 {
		t.Fatalf("WhatsOnChain received %d requests, want 2", got)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("check returned after %v, before the hold ended", elapsed)
	}
}

func TestStrictWaitsOutShortHoldRunningAtStart(t *testing.T) {
	h, w, p, coin := strictFixture(t, nil, defaultOrder...)
	h.hold(txsource.WhatsOnChain, 1, "1")
	id, _, _ := strings.Cut(coin, ".")
	if _, _, _, err := p.SpentStatus(t.Context(), txsource.WhatsOnChain, id, 0); err == nil {
		t.Fatal("the priming request was not held")
	}
	if hold, _ := p.CooldownHold(txsource.WhatsOnChain); hold == nil {
		t.Fatal("no hold is running at the check's start")
	}
	if ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, ""); !ok {
		t.Fatalf("a running one-second hold refused the coin: %+v", refusal)
	}
	if got := h.requests(txsource.WhatsOnChain); got != 2 {
		t.Fatalf("WhatsOnChain received %d requests, want the priming one and one fresh", got)
	}
}

func TestStrictRefusesLongHoldWithoutWaiting(t *testing.T) {
	h, w, _, coin := strictFixture(t, nil, defaultOrder...)
	h.hold(txsource.WhatsOnChain, 1, "3600")
	start := time.Now()
	ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, "")
	if ok || refusal != (StrictRefusal{Reason: ReasonRateLimited, Provider: txsource.WhatsOnChain}) {
		t.Fatalf("an hour's hold gave %t, %+v", ok, refusal)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("check waited %v on an hour's hold", elapsed)
	}
	if got := h.requests(txsource.WhatsOnChain); got != 1 {
		t.Fatalf("WhatsOnChain received %d requests, want 1", got)
	}
}

func TestStrictWaitsAtMostTwoMinimumCooldowns(t *testing.T) {
	minimum := time.Second
	policies := txsource.Policies{txsource.WhatsOnChain: {CooldownMin: minimum}}
	h, w, _, coin := strictFixture(t, policies, defaultOrder...)
	h.hold(txsource.WhatsOnChain, -1, "1")
	start := time.Now()
	ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, "")
	elapsed := time.Since(start)
	if ok || refusal.Reason != ReasonRateLimited {
		t.Fatalf("a provider that never answers gave %t, %+v", ok, refusal)
	}
	if elapsed > 2*minimum+500*time.Millisecond {
		t.Fatalf("check waited %v, more than two minimum cool-downs", elapsed)
	}
	if got := h.requests(txsource.WhatsOnChain); got != 3 {
		t.Fatalf("WhatsOnChain received %d requests, want 3", got)
	}
}

func TestStrictStillRefuses(t *testing.T) {
	spender, other := spenders()
	cases := []struct {
		name   string
		setup  func(*heldStub, *txsource.Providers, string)
		reason string
		from   string
	}{
		{"bitails daily cap", func(h *heldStub, p *txsource.Providers, coin string) {
			id, _, _ := strings.Cut(coin, ".")
			for i := 0; i < 1000; i++ {
				if _, _, _, err := p.SpentStatus(context.Background(), txsource.Bitails, id, 0); err != nil {
					panic(err)
				}
			}
		}, ReasonRateLimited, txsource.Bitails},
		{"5xx", func(h *heldStub, _ *txsource.Providers, _ string) {
			h.set(txsource.BananaBlocks, answerStatus(http.StatusBadGateway))
		}, ReasonNotEnoughProviders, txsource.BananaBlocks},
		{"unusable reply", func(h *heldStub, _ *txsource.Providers, _ string) {
			h.set(txsource.BananaBlocks, func(string, string, uint32) (int, string) { return http.StatusOK, `{}` })
		}, StatusUnknown, txsource.BananaBlocks},
		{"spent by another transaction", func(h *heldStub, _ *txsource.Providers, _ string) {
			h.set(txsource.WhatsOnChain, answerSpentBy(other))
		}, StatusSpent, txsource.WhatsOnChain},
	}
	for _, question := range []struct{ name, retry string }{{"retry", spender}, {"fresh", ""}} {
		for _, c := range cases {
			t.Run(question.name+"/"+c.name, func(t *testing.T) {
				policies := txsource.Policies{txsource.Bitails: {RatePerSec: 1e6, Burst: 1000}}
				h, w, p, coin := strictFixture(t, policies, defaultOrder...)
				c.setup(h, p, coin)
				before := h.requests(c.from)
				start := time.Now()
				ok, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, question.retry)
				if ok || refusal != (StrictRefusal{Reason: c.reason, Provider: c.from}) {
					t.Fatalf("got %t, %+v", ok, refusal)
				}
				if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
					t.Fatalf("check waited %v", elapsed)
				}
				if c.reason == ReasonRateLimited && h.requests(c.from) != before {
					t.Fatalf("a capped provider was asked again")
				}
			})
		}
	}
}

func TestStrictRetryRule(t *testing.T) {
	spender, other := spenders()
	cases := []struct {
		name    string
		order   []string
		answers map[string]stubAnswer
		retry   string
		want    bool
	}{
		{"spent by the retried tx, bitails cannot confirm", defaultOrder, map[string]stubAnswer{
			txsource.WhatsOnChain: answerSpentBy(spender), txsource.BananaBlocks: answerSpentBy(spender), txsource.Bitails: answerSpentBy(spender),
		}, spender, true},
		{"unspent and spent by the retried tx", defaultOrder, map[string]stubAnswer{
			txsource.WhatsOnChain: answerUnspent, txsource.BananaBlocks: answerSpentBy(spender), txsource.Bitails: answerUnspent,
		}, spender, true},
		{"whatsonchain spent by another tx", defaultOrder, map[string]stubAnswer{
			txsource.WhatsOnChain: answerSpentBy(other), txsource.BananaBlocks: answerSpentBy(spender), txsource.Bitails: answerSpentBy(spender),
		}, spender, false},
		{"only bitails, cannot confirm", []string{txsource.Bitails}, map[string]stubAnswer{
			txsource.Bitails: answerSpentBy(spender),
		}, spender, false},
		{"only bitails, unspent", []string{txsource.Bitails}, map[string]stubAnswer{
			txsource.Bitails: answerUnspent,
		}, spender, false},
		{"bananablocks failing", defaultOrder, map[string]stubAnswer{
			txsource.WhatsOnChain: answerSpentBy(spender), txsource.BananaBlocks: answerStatus(http.StatusBadGateway), txsource.Bitails: answerSpentBy(spender),
		}, spender, false},
		{"fresh question, bitails cannot confirm", defaultOrder, map[string]stubAnswer{
			txsource.WhatsOnChain: answerUnspent, txsource.BananaBlocks: answerUnspent, txsource.Bitails: answerSpentBy(spender),
		}, "", false},
		{"fresh question, only bitails unspent", []string{txsource.Bitails}, map[string]stubAnswer{
			txsource.Bitails: answerUnspent,
		}, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, w, _, coin := strictFixture(t, nil, c.order...)
			for name, answer := range c.answers {
				h.set(name, answer)
			}
			if got, refusal := w.CheckUnspentEverywhereDetailed(t.Context(), coin, c.retry); got != c.want {
				t.Fatalf("got %t (%+v), want %t", got, refusal, c.want)
			}
		})
	}
}

func TestNormalLookupDoesNotWaitOutA429(t *testing.T) {
	h, w, _, coin := strictFixture(t, nil, txsource.WhatsOnChain, txsource.BananaBlocks)
	h.hold(txsource.WhatsOnChain, 1, "1")
	start := time.Now()
	spent, _, err := w.Check(t.Context(), coin)
	if err != nil || spent {
		t.Fatalf("lookup gave spent %t, error %v; want BananaBlocks' unspent", spent, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond || h.requests(txsource.WhatsOnChain) != 1 {
		t.Fatalf("lookup took %v and sent WhatsOnChain %d requests", elapsed, h.requests(txsource.WhatsOnChain))
	}

	h, w, _, coin = strictFixture(t, nil, txsource.WhatsOnChain)
	h.hold(txsource.WhatsOnChain, 1, "1")
	if _, _, err := w.Check(t.Context(), coin); err == nil || h.requests(txsource.WhatsOnChain) != 1 {
		t.Fatalf("a lone held provider gave error %v after %d requests", err, h.requests(txsource.WhatsOnChain))
	}
}

func TestStrictReasksAHeldProviderAtMostTwice(t *testing.T) {
	// One-second holds sit well inside the default one-minute bound, so only
	// the re-ask cap ends this.
	h, w, _, coin := strictFixture(t, nil, defaultOrder...)
	h.hold(txsource.WhatsOnChain, -1, "1")
	ctx, cancel := context.WithTimeout(t.Context(), 4500*time.Millisecond)
	defer cancel()
	ok, refusal := w.CheckUnspentEverywhereDetailed(ctx, coin, "")
	if ok || refusal != (StrictRefusal{Reason: ReasonRateLimited, Provider: txsource.WhatsOnChain}) {
		t.Fatalf("a provider that always answers 429 gave %t, %+v", ok, refusal)
	}
	if got := h.requests(txsource.WhatsOnChain); got != 3 {
		t.Fatalf("WhatsOnChain received %d requests in one call, want 3", got)
	}
}
