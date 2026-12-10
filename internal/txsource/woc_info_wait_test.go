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

const wocInfoWaitMinimum = 30 * time.Millisecond

func wocInfoWaitProviders(t *testing.T, handler http.HandlerFunc) *Providers {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	p, err := NewProvidersWithPolicies([]string{WhatsOnChain}, URLOverrides{WhatsOnChain: server.URL}, nil, Policies{
		WhatsOnChain: {RatePerSec: 1000, Burst: 1, RequestTimeout: time.Second, CooldownMin: wocInfoWaitMinimum, CooldownMax: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFetchWhatsOnChainTxInfoWaitingCooldownWaitsForShortHold(t *testing.T) {
	var hits atomic.Int32
	p := wocInfoWaitProviders(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	start := time.Now()
	_, err := p.FetchWhatsOnChainTxInfoWaitingCooldown(context.Background(), fixtureTxid, "", time.Second)
	if !IsNotFound(err) {
		t.Fatalf("error = %v, want provider not-found", err)
	}
	if waited := time.Since(start); waited < wocInfoWaitMinimum/2 || waited > 5*wocInfoWaitMinimum {
		t.Fatalf("waited %v, want about one short hold", waited)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

func TestFetchWhatsOnChainTxInfoWaitingCooldownSkipsLongHold(t *testing.T) {
	var hits atomic.Int32
	p := wocInfoWaitProviders(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	start := time.Now()
	_, err := p.FetchWhatsOnChainTxInfoWaitingCooldown(context.Background(), fixtureTxid, "", time.Second)
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("error = %v, want miss", err)
	}
	if elapsed := time.Since(start); elapsed > 5*wocInfoWaitMinimum {
		t.Fatalf("long hold returned after %v, want no wait", elapsed)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

func TestFetchWhatsOnChainTxInfoWaitingCooldownHonoursCancellation(t *testing.T) {
	p := wocInfoWaitProviders(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	ctx, cancel := context.WithTimeout(context.Background(), wocInfoWaitMinimum/3)
	defer cancel()
	_, err := p.FetchWhatsOnChainTxInfoWaitingCooldown(ctx, fixtureTxid, "", time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want deadline exceeded", err)
	}
}

func TestFetchWhatsOnChainTxInfoWaitingCooldownCapsRepeatedHolds(t *testing.T) {
	var hits atomic.Int32
	p := wocInfoWaitProviders(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	})
	start := time.Now()
	_, err := p.FetchWhatsOnChainTxInfoWaitingCooldown(context.Background(), fixtureTxid, "", time.Second)
	if !errors.Is(err, ErrMiss) {
		t.Fatalf("error = %v, want miss", err)
	}
	if waited := time.Since(start); waited < wocInfoWaitMinimum || waited > 5*wocInfoWaitMinimum {
		t.Fatalf("waited %v, want no more than two short holds", waited)
	}
	if got := hits.Load(); got < 2 || got > 3 {
		t.Fatalf("requests = %d, want repeated attempts bounded by the wait cap", got)
	}
}
