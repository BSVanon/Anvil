package spendwatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func unspentRegressionResponse(r *http.Request) *http.Response {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch r.URL.Host {
	case "woc.invalid":
		return regressionResponse(http.StatusNotFound, "")
	case "bb.invalid":
		return regressionResponse(http.StatusOK, fmt.Sprintf(`{"txid":%q,"vout":%s,"spent":false}`, parts[len(parts)-3], parts[len(parts)-2]))
	default:
		return regressionResponse(http.StatusOK, fmt.Sprintf(`{"txid":%q,"index":%s,"status":"exists","spent":false}`, parts[len(parts)-4], parts[len(parts)-2]))
	}
}

func TestSpentStatusPassTwoUsesEarliestGate(t *testing.T) {
	var bitailsCalls atomic.Int64
	p := regressionProviders(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "bitails.invalid" {
			bitailsCalls.Add(1)
		}
		return unspentRegressionResponse(r), nil
	}, txsource.WhatsOnChain, txsource.Bitails)
	txid := fakeOutpoint(20)[:64]
	if _, _, _, err := p.SpentStatus(context.Background(), txsource.WhatsOnChain, txid, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := p.SpentStatus(context.Background(), txsource.Bitails, txid, 0); err != nil {
		t.Fatal(err)
	}
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: p})
	ctx, cancel := context.WithTimeout(context.Background(), 220*time.Millisecond)
	defer cancel()
	if spent, _, err := w.Check(ctx, fakeOutpoint(21)); err != nil || spent {
		t.Fatalf("spent=%v err=%v", spent, err)
	}
	if got := bitailsCalls.Load(); got != 2 {
		t.Fatalf("Bitails calls=%d, want the prime and pass-two answer", got)
	}
}

func TestSpentStatusReprobesAfterEarliestGateIsExtended(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var first sync.Once
	var bbCalls atomic.Int64
	p := regressionProviders(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "woc.invalid" {
			blocked := false
			first.Do(func() { blocked = true; close(started) })
			if blocked {
				<-release
				resp := regressionResponse(http.StatusTooManyRequests, "")
				resp.Header.Set("Retry-After", "60")
				return resp, nil
			}
			return regressionResponse(http.StatusNotFound, ""), nil
		}
		bbCalls.Add(1)
		return unspentRegressionResponse(r), nil
	}, txsource.WhatsOnChain, txsource.BananaBlocks)
	txid := fakeOutpoint(30)[:64]
	primeDone := make(chan error, 1)
	go func() {
		_, _, _, err := p.SpentStatus(context.Background(), txsource.WhatsOnChain, txid, 0)
		primeDone <- err
	}()
	<-started
	time.Sleep(120 * time.Millisecond)
	if _, _, _, err := p.SpentStatus(context.Background(), txsource.BananaBlocks, txid, 0); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(release)
	}()
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: p})
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	if spent, _, err := w.Check(ctx, fakeOutpoint(31)); err != nil || spent {
		t.Fatalf("later provider was not used: spent=%v err=%v", spent, err)
	}
	if err := <-primeDone; err == nil {
		t.Fatal("the in-flight 429 prime unexpectedly succeeded")
	}
	if got := bbCalls.Load(); got != 2 {
		t.Fatalf("BananaBlocks calls=%d, want the prime and successful retry", got)
	}
}

func TestCheckDoesNotCacheAnswerWhenProviderCancelsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int64
	p := regressionProviders(t, func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			cancel()
		}
		return regressionResponse(http.StatusNotFound, ""), nil
	}, txsource.WhatsOnChain)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: p})
	if _, _, err := w.Check(ctx, fakeOutpoint(23)); !errors.Is(err, context.Canceled) {
		t.Fatalf("first check got %v, want context canceled", err)
	}
	if _, _, err := w.Check(context.Background(), fakeOutpoint(23)); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider calls=%d, want 2 after the uncached canceled answer", got)
	}
}

func TestProviderParseErrorAfterCancellationMapsToContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := regressionProviders(t, func(*http.Request) (*http.Response, error) {
		cancel()
		return regressionResponse(http.StatusOK, "not-json"), nil
	}, txsource.WhatsOnChain)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: p})
	if _, _, err := w.Check(ctx, fakeOutpoint(24)); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context canceled", err)
	}
}

func TestDoneContextDoesNotReadCachedUnspent(t *testing.T) {
	p := regressionProviders(t, func(*http.Request) (*http.Response, error) {
		return regressionResponse(http.StatusNotFound, ""), nil
	}, txsource.WhatsOnChain)
	w := New(Config{RequestGap: time.Millisecond, Verifier: alwaysVerified, Providers: p})
	outpoint := fakeOutpoint(25)
	if spent, _, err := w.Check(context.Background(), outpoint); err != nil || spent {
		t.Fatalf("priming check: spent=%v err=%v", spent, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := w.Check(ctx, outpoint); !errors.Is(err, context.Canceled) {
		t.Fatalf("cached check got %v, want context canceled", err)
	}
}
