package txsource

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type rawWaitTransport func(*http.Request) (*http.Response, error)

func (f rawWaitTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func rawWaitResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func rawWaitProviders(t *testing.T, order []string, rt http.RoundTripper) *Providers {
	t.Helper()
	p, err := NewProviders(order, URLOverrides{
		WhatsOnChain: "http://woc.invalid", BananaBlocks: "http://bb.invalid", Bitails: "http://bitails.invalid",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range p.clients {
		c.http.Transport = rt
		c.gate.dailyCap = 0
	}
	return p
}

func TestFetchRawTxWaitsWhenEveryGateIsBrieflyBusy(t *testing.T) {
	raw := []byte{1, 2, 3, 4}
	txid := realTxid(raw)
	body := hex.EncodeToString(raw)
	var calls atomic.Int64
	p := rawWaitProviders(t, []string{WhatsOnChain, BananaBlocks, Bitails}, rawWaitTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.Host == "bitails.invalid" {
			return rawWaitResponse(http.StatusOK, body), nil
		}
		return rawWaitResponse(http.StatusNotFound, ""), nil
	}))
	for _, c := range p.clients {
		c.gate.gap = 80 * time.Millisecond
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, source, err := p.FetchRawTx(ctx, txid); err != nil || source != Bitails {
		t.Fatalf("first fetch: source=%q err=%v", source, err)
	}
	start := time.Now()
	if _, source, err := p.FetchRawTx(ctx, txid); err != nil || source != Bitails {
		t.Fatalf("second fetch: source=%q err=%v", source, err)
	}
	if waited := time.Since(start); waited < 40*time.Millisecond {
		t.Fatalf("second fetch waited only %v; all three gates were busy", waited)
	}
	if got := calls.Load(); got != 6 {
		t.Fatalf("provider calls=%d, want three per successful fetch", got)
	}
}

func TestFetchRawTxContextEndsDuringPacingWait(t *testing.T) {
	raw := []byte{5, 6, 7, 8}
	txid := realTxid(raw)
	body := hex.EncodeToString(raw)
	var calls atomic.Int64
	p := rawWaitProviders(t, []string{WhatsOnChain}, rawWaitTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return rawWaitResponse(http.StatusOK, body), nil
	}))
	p.clients[0].gate.gap = 100 * time.Millisecond
	if _, _, err := p.FetchRawTx(context.Background(), txid); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := p.FetchRawTx(ctx, txid); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context deadline exceeded", err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, _, err := p.FetchRawTx(context.Background(), txid); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider calls=%d, want the priming and post-deadline fetches only", got)
	}
}

func TestFetchRawTxSkips429Cooldown(t *testing.T) {
	raw := []byte{9, 10, 11, 12}
	txid := realTxid(raw)
	var calls atomic.Int64
	p := rawWaitProviders(t, []string{WhatsOnChain}, rawWaitTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := rawWaitResponse(http.StatusTooManyRequests, "")
		resp.Header.Set("Retry-After", "60")
		return resp, nil
	}))
	if _, _, err := p.FetchRawTx(context.Background(), txid); !errors.Is(err, ErrMiss) {
		t.Fatalf("first fetch got %v, want a miss after 429", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := p.FetchRawTx(ctx, txid); !errors.Is(err, ErrMiss) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cool-down fetch got %v, want an immediate miss", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls=%d, want no call during the cool-down", got)
	}
}

func TestWhatsOnChainSpentStatus400IsProviderError(t *testing.T) {
	p := rawWaitProviders(t, []string{WhatsOnChain}, rawWaitTransport(func(*http.Request) (*http.Response, error) {
		return rawWaitResponse(http.StatusBadRequest, "Bad Request"), nil
	}))
	spent, _, _, err := p.SpentStatus(context.Background(), WhatsOnChain, strings.Repeat("1", 64), 0)
	if err == nil || spent {
		t.Fatalf("spent=%v err=%v, want a provider error", spent, err)
	}
}
