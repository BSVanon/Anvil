package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/spendwatch"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type spentWireProofs struct{}

func (spentWireProofs) GetBEEF(string) ([]byte, error) { return nil, errors.New("not found") }

type spentWireStatusFetcher struct {
	status spv.TxStatusResult
}

func (f spentWireStatusFetcher) TxStatus(string) (*spv.TxStatusResult, error) {
	status := f.status
	return &status, nil
}

func (spentWireStatusFetcher) FetchBEEF(string) ([]byte, string, error) {
	return nil, "", errors.New("no proof")
}

type spentWireRoundTripper func(*http.Request) (*http.Response, error)

func (f spentWireRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func spentWireSource(t *testing.T) *transaction.Transaction {
	t.Helper()
	lockingScript := script.Script{script.OpTRUE}
	tx := transaction.NewTransaction()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lockingScript})
	return tx
}

func TestSpendVerificationCheckSourceMapsAcceptedStatuses(t *testing.T) {
	source := spentWireSource(t)
	for _, tt := range []struct {
		name string
		up   spv.TxStatusResult
		want spendwatch.SourceStatus
	}{
		{name: "seen on network", up: spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK"}, want: spendwatch.SourceMempool},
		{name: "mined", up: spv.TxStatusResult{Found: true, Mined: true, Status: "MINED"}, want: spendwatch.SourceMined},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tracker := &trackSource{
				proofs: spentWireProofs{}, fetcher: spentWireStatusFetcher{status: tt.up},
				rawTx: func(context.Context, string) ([]byte, error) { return source.Bytes(), nil },
			}
			gotTx, gotStatus, err := (&spendVerification{source: tracker}).checkSource(t.Context(), source.TxID().String())
			if err != nil || gotTx == nil || gotTx.TxID().String() != source.TxID().String() || gotStatus != tt.want {
				t.Fatalf("tx=%v status=%q err=%v, want txid=%s status=%q", gotTx != nil, gotStatus, err, source.TxID(), tt.want)
			}
		})
	}
}

func TestSpentRouteWiringSharesProvidersAndAppliesSpentConfig(t *testing.T) {
	source := spentWireSource(t)
	txid := source.TxID().String()
	var providerCalls, outsideCalls atomic.Int64
	oldTransport := http.DefaultTransport
	http.DefaultTransport = spentWireRoundTripper(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Host {
		case "bb.invalid":
			body = `{"spent":false,"txid":"` + txid + `","vout":0}`
		case "bitails.invalid":
			body = `{"txid":"` + txid + `","index":0,"status":"exists","spent":false}`
		default:
			outsideCalls.Add(1)
			return nil, errors.New("unexpected provider")
		}
		providerCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: r,
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = oldTransport })

	providers, err := txsource.NewProviders(
		[]string{txsource.BananaBlocks, txsource.Bitails},
		txsource.URLOverrides{BananaBlocks: "http://bb.invalid", Bitails: "http://bitails.invalid"},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte("[spent]\nunspent_ttl = \"5ms\"\nrate_per_min = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	tracker := &trackSource{
		proofs:  spentWireProofs{},
		fetcher: spentWireStatusFetcher{status: spv.TxStatusResult{Found: true, Status: "SEEN_ON_NETWORK"}},
		rawTx:   func(context.Context, string) ([]byte, error) { return source.Bytes(), nil },
	}
	spends := &spendVerification{providers: providers, source: tracker}
	wiring := newSpentRouteWiring(cfg.Spent, spends, slog.New(slog.NewTextHandler(io.Discard, nil)))

	first, err := wiring.checker.CheckDetailed(t.Context(), txid+"_0")
	if err != nil || first.Status != spendwatch.StatusUnspent || first.Source != spendwatch.SourceMempool || first.ProvidersAgreeing != 2 || first.Cached {
		t.Fatalf("first route check = %+v err=%v", first, err)
	}
	second, err := wiring.checker.CheckDetailed(t.Context(), txid+"_0")
	if err != nil || !second.Cached || providerCalls.Load() != 2 {
		t.Fatalf("cached route check = %+v err=%v calls=%d", second, err, providerCalls.Load())
	}
	time.Sleep(20 * time.Millisecond)
	third, err := wiring.checker.CheckDetailed(t.Context(), txid+"_0")
	if err != nil || third.Cached || providerCalls.Load() != 4 || outsideCalls.Load() != 0 {
		t.Fatalf("expired route check = %+v err=%v provider calls=%d outside=%d", third, err, providerCalls.Load(), outsideCalls.Load())
	}

	srv := api.NewServer(api.ServerConfig{SpentChecker: wiring.checker, SpentRatePerMin: wiring.ratePerMin})
	request := func() int {
		req := httptest.NewRequest(http.MethodGet, "/tx/"+txid+"/0/spent", nil)
		req.RemoteAddr = "192.0.2.44:1234"
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w.Code
	}
	if a, b, c := request(), request(), request(); a != http.StatusOK || b != http.StatusOK || c != http.StatusTooManyRequests {
		t.Fatalf("rate_per_min route statuses = %d, %d, %d", a, b, c)
	}
}
