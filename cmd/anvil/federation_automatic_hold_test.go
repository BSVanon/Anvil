package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/BSVanon/Anvil/internal/wallet"
)

// heldProviders stands in for the three default providers' spent-status
// endpoints, all answering unspent, except that a provider's requests listed
// in its hold set answer 429 with that Retry-After, and those listed in its
// replies answer with that reply. Request numbers count from 1 per provider;
// asked lists the txid of each request.
type heldProviders struct {
	srv     *httptest.Server
	mu      sync.Mutex
	calls   map[string]int
	asked   map[string][]string
	holds   map[string]map[int]string
	replies map[string]map[int]http.HandlerFunc
}

func newHeldProviders(t *testing.T) *heldProviders {
	t.Helper()
	h := &heldProviders{calls: map[string]int{}, asked: map[string][]string{}, holds: map[string]map[int]string{}, replies: map[string]map[int]http.HandlerFunc{}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 5 {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		provider, txid, vout := parts[0], parts[2], parts[3]
		h.mu.Lock()
		h.calls[provider]++
		h.asked[provider] = append(h.asked[provider], txid)
		retryAfter, held := h.holds[provider][h.calls[provider]]
		if every, ok := h.holds[provider][0]; ok {
			retryAfter, held = every, true
		}
		reply := h.replies[provider][h.calls[provider]]
		if every := h.replies[provider][0]; every != nil {
			reply = every
		}
		h.mu.Unlock()
		switch {
		case held:
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
		case reply != nil:
			reply(w, r)
		case provider == txsource.WhatsOnChain:
			w.WriteHeader(http.StatusNotFound)
		case provider == txsource.BananaBlocks:
			_, _ = fmt.Fprintf(w, `{"spent":false,"txid":"%s","vout":%s}`, txid, vout)
		default:
			_, _ = fmt.Fprintf(w, `{"txid":"%s","index":%s,"status":"exists","spent":false}`, txid, parts[4])
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// hold makes provider's request n answer 429; n 0 holds every request.
func (h *heldProviders) hold(provider string, n int, retryAfter string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holds[provider] == nil {
		h.holds[provider] = map[int]string{}
	}
	h.holds[provider][n] = retryAfter
}

// reply makes provider's request n answer with reply; n 0 is every request.
func (h *heldProviders) reply(provider string, n int, reply http.HandlerFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.replies[provider] == nil {
		h.replies[provider] = map[int]http.HandlerFunc{}
	}
	h.replies[provider][n] = reply
}

// txids lists the txid of each request provider received.
func (h *heldProviders) txids(provider string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.asked[provider])
}

func (h *heldProviders) requests(provider string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[provider]
}

func (h *heldProviders) watcher(t *testing.T) *spendwatch.Watcher {
	t.Helper()
	p, err := txsource.NewProviders([]string{txsource.WhatsOnChain, txsource.BananaBlocks, txsource.Bitails}, txsource.URLOverrides{
		WhatsOnChain: h.srv.URL + "/" + txsource.WhatsOnChain,
		BananaBlocks: h.srv.URL + "/" + txsource.BananaBlocks,
		Bitails:      h.srv.URL + "/" + txsource.Bitails,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return spendwatch.New(spendwatch.Config{RequestGap: time.Nanosecond, Providers: p})
}

// countedStrict counts the strict checks the mint asks for.
type countedStrict struct {
	*spendwatch.Watcher
	calls atomic.Int32
}

func (c *countedStrict) CheckUnspentEverywhereDetailed(ctx context.Context, coin, retry string) (bool, spendwatch.StrictRefusal) {
	c.calls.Add(1)
	return c.Watcher.CheckUnspentEverywhereDetailed(ctx, coin, retry)
}

// heldMint is an automatic mint whose funding checks reach heldProviders,
// with the attempt's log lines in logs.
func heldMint(t *testing.T, coins int) (*heldProviders, *countedStrict, *observedAdvertPoster, *federation.Advertiser, *bytes.Buffer) {
	t.Helper()
	funding := openFundedAdvertWallet(t, 50_000, nil, true)
	for i := 1; i < coins; i++ {
		funding.addFunding(t, 50_000, true)
	}
	dir := t.TempDir()
	p, verify, _ := newAdvertPosterFixture(t, dir, funding)
	h := newHeldProviders(t)
	strict := &countedStrict{Watcher: h.watcher(t)}
	verify.spends = strict
	adv := federation.NewAdvertiser(funding.wallet.Wallet(), advertNewDomain, nil, nil, nil)
	actions := openAutomaticAdverts(dir, p, funding.wallet, funding.key, verify)
	logs := &bytes.Buffer{}
	actions.logger = slog.New(slog.NewTextHandler(logs, nil))
	adv.Automatic = actions
	return h, strict, p, adv, logs
}

func TestAutomaticMintWaitsOutShortHoldAtSubmit(t *testing.T) {
	h, _, p, adv, logs := heldMint(t, 1)
	h.hold(txsource.WhatsOnChain, 2, "1") // the submit() re-check's request
	start := time.Now()
	if _, err := adv.CreateAdvertisements(oneAdvert); err != nil || len(p.submitted) != 1 {
		t.Fatalf("mint error %v, submissions %v", err, p.submitted)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("mint finished after %v, before the hold ended", elapsed)
	}
	if got := h.requests(txsource.WhatsOnChain); got != 3 {
		t.Fatalf("WhatsOnChain received %d requests, want selection, held re-check, fresh re-check", got)
	}
	if strings.Contains(logs.String(), "advert funding check refused") {
		t.Fatalf("a submitted mint logged a refusal: %s", logs)
	}
}

func TestAutomaticMintAbortsOnLongHoldAtSubmit(t *testing.T) {
	h, _, p, adv, logs := heldMint(t, 1)
	h.hold(txsource.WhatsOnChain, 2, "3600")
	if _, err := adv.CreateAdvertisements(oneAdvert); !errors.Is(err, wallet.ErrAdvertFunding) || len(p.submitted) != 0 || p.reference != "" {
		t.Fatalf("mint error %v, submissions %v, module reached %t", err, p.submitted, p.reference != "")
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "level=INFO") || !strings.Contains(lines[0], `msg="advert funding check refused"`) ||
		!strings.Contains(lines[0], "class="+spendwatch.ReasonRateLimited) || !strings.Contains(lines[0], "provider="+txsource.WhatsOnChain) {
		t.Fatalf("log lines %q, want one Info line naming the class and provider", lines)
	}
}

func TestAutomaticMintSelectionStopsOnEveryCoinRefusal(t *testing.T) {
	h, strict, _, adv, logs := heldMint(t, 3)
	for _, name := range []string{txsource.WhatsOnChain, txsource.BananaBlocks, txsource.Bitails} {
		h.hold(name, 0, "3600")
	}
	if _, err := adv.CreateAdvertisements(oneAdvert); !errors.Is(err, wallet.ErrAdvertFunding) {
		t.Fatalf("mint error %v", err)
	}
	if got := strict.calls.Load(); got != 1 {
		t.Fatalf("selection asked %d strict checks across three coins, want 1", got)
	}
	for _, name := range []string{txsource.WhatsOnChain, txsource.BananaBlocks, txsource.Bitails} {
		if got := h.requests(name); got != 1 {
			t.Errorf("%s received %d requests, want 1", name, got)
		}
	}
	if n := strings.Count(logs.String(), "advert funding check refused"); n != 1 {
		t.Fatalf("%d refusal lines, want 1: %s", n, logs)
	}
}
