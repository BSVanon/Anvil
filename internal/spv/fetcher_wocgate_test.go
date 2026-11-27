package spv

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
)

type spvRoundTripFunc func(*http.Request) (*http.Response, error)

func (f spvRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func spvHTTPResponse(req *http.Request, code int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: body, Request: req}
}

func TestFetchBlockHeightMakesNoCallDuringWhatsOnChainBackoff(t *testing.T) {
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	var txInfoHits atomic.Int32
	http.DefaultTransport = spvRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/hex") {
			resp := spvHTTPResponse(req, http.StatusTooManyRequests, io.NopCloser(strings.NewReader("limited")))
			resp.Header.Set("Retry-After", "3600")
			return resp, nil
		}
		txInfoHits.Add(1)
		return spvHTTPResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(`{"blockheight":977000}`))), nil
	})

	txid := strings.Repeat("ab", 32)
	providers, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: "https://woc.invalid"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := providers.FetchRawTx(context.Background(), txid); !errors.Is(err, txsource.ErrMiss) {
		t.Fatalf("prime 429: %v", err)
	}
	f := NewProofFetcher(nil, slog.Default())
	f.SetProviders(providers)
	if _, err := f.fetchBlockHeight(context.Background(), txid); err == nil {
		t.Fatal("height lookup during backoff unexpectedly succeeded")
	}
	if txInfoHits.Load() != 0 {
		t.Fatalf("tx-info endpoint called %d time(s) during the shared backoff", txInfoHits.Load())
	}
}

func TestLegacyHeightLookupCarriesContext(t *testing.T) {
	f := NewProofFetcher(nil, slog.Default())
	var calls atomic.Int32
	f.httpClient.Transport = spvRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return spvHTTPResponse(req, http.StatusOK, io.NopCloser(strings.NewReader(`{"blockheight":977000}`))), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.fetchBlockHeight(ctx, strings.Repeat("ab", 32)); !errors.Is(err, context.Canceled) {
		t.Fatalf("height lookup error = %v, want canceled context", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("transport called %d time(s) for a canceled height lookup", calls.Load())
	}
}

type spvObservedBody struct {
	reader *strings.Reader
	read   int
	closed bool
}

func (b *spvObservedBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.read += n
	return n, err
}

func (b *spvObservedBody) Close() error { b.closed = true; return nil }

func TestHeightLookupDrainsAndClosesErrorResponse(t *testing.T) {
	f := NewProofFetcher(nil, slog.Default())
	body := &spvObservedBody{reader: strings.NewReader("upstream error")}
	f.httpClient.Transport = spvRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return spvHTTPResponse(req, http.StatusBadGateway, body), nil
	})
	_, _ = f.fetchBlockHeight(context.Background(), strings.Repeat("ab", 32))
	if !body.closed || body.read != len("upstream error") {
		t.Fatalf("body closed=%v read=%d, want closed and fully drained", body.closed, body.read)
	}
}

func TestDrainAndCloseBodyLimitsReadBeforeClosing(t *testing.T) {
	body := &spvObservedBody{reader: strings.NewReader(strings.Repeat("x", 64<<10+1))}
	drainAndCloseBody(body)
	if !body.closed || body.read != 64<<10 {
		t.Fatalf("body closed=%v read=%d, want closed and %d bytes drained", body.closed, body.read, 64<<10)
	}
}
