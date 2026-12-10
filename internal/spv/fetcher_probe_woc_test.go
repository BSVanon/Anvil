package spv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// wocProviderFetcher is a fetcher whose WhatsOnChain probe goes through the
// provider list's WhatsOnChain client, as on every node.
func wocProviderFetcher(t *testing.T, handler http.HandlerFunc, apiKey string) *ProofFetcher {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	f := NewProofFetcher(nil, slog.Default())
	f.SetProviders(mustProviders(t, []string{txsource.WhatsOnChain},
		txsource.URLOverrides{WhatsOnChain: srv.URL, WhatsOnChainAPIKey: apiKey}))
	return f
}

func wocProviderFetcherWithPolicy(t *testing.T, handler http.HandlerFunc, policy txsource.SourcePolicy) *ProofFetcher {
	t.Helper()
	providers := wocProvidersWithPolicy(t, handler, policy)
	f := NewProofFetcher(nil, slog.Default())
	f.SetProviders(providers)
	return f
}

func wocProvidersWithPolicy(t *testing.T, handler http.HandlerFunc, policy txsource.SourcePolicy) *txsource.Providers {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	providers, err := txsource.NewProvidersWithPolicies([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: srv.URL}, nil, txsource.Policies{txsource.WhatsOnChain: policy})
	if err != nil {
		t.Fatal(err)
	}
	return providers
}

func onlyWoCAnswer(t *testing.T, f *ProofFetcher) TxSourceAnswer {
	t.Helper()
	return onlyWoCAnswerCtx(t, f, context.Background())
}

func onlyWoCAnswerCtx(t *testing.T, f *ProofFetcher, ctx context.Context) TxSourceAnswer {
	t.Helper()
	answers := f.ProbeTxSources(ctx, statusTestTxID)
	if len(answers) != 1 || answers[0].Source != BEEFSourceWoC {
		t.Fatalf("answers=%+v, want one WoC answer", answers)
	}
	return answers[0]
}

// R4: through the provider list, WhatsOnChain's 404 is a positive not-found
// and its record of the txid is found, and the configured API key is sent.
func TestProbeWoCUsesProviderClient(t *testing.T) {
	var auth atomic.Value
	var serve atomic.Bool
	record := fmt.Sprintf(`{"txid":%q,"blockheight":900500,"blockhash":"00ef"}`, statusTestTxID)
	f := wocProviderFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		switch {
		case r.URL.Path != "/tx/"+statusTestTxID:
			w.WriteHeader(http.StatusInternalServerError)
		case !serve.Load():
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(record))
		}
	}, "probe-api-key")
	if answer := onlyWoCAnswer(t, f); answer.Found || answer.Err != nil {
		t.Fatalf("answer %+v, want a positive not-found", answer)
	}
	if got, _ := auth.Load().(string); got != "probe-api-key" {
		t.Fatalf("Authorization %q, want the configured WhatsOnChain API key", got)
	}
	serve.Store(true)
	answer := onlyWoCAnswer(t, f)
	if !answer.Found || answer.Err != nil || !answer.Mined || answer.BlockHeight != 900500 || !answer.BlockEvidence {
		t.Fatalf("answer %+v, want a record mined at 900500", answer)
	}
}

// R4: WhatsOnChain's 429 is a fault, never a not-found, and so is every
// probe during the cool-down it starts in the shared gate. Those probes make
// no request.
func TestProbeWoC429AndGateHoldAreFaults(t *testing.T) {
	var hits atomic.Int32
	f := wocProviderFetcher(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}, "")
	if answer := onlyWoCAnswer(t, f); answer.Err == nil || answer.Found {
		t.Fatalf("answer to a 429 %+v, want a fault", answer)
	}
	answer := onlyWoCAnswer(t, f)
	var refusal *txsource.GateRefusal
	if answer.Err == nil || answer.Found || !errors.As(answer.Err, &refusal) || !refusal.Cooldown {
		t.Fatalf("answer during the cool-down %+v, want the gate's refusal", answer)
	}
	if hits.Load() != 1 {
		t.Fatalf("WhatsOnChain asked %d times, want 1: the cool-down makes no request", hits.Load())
	}
}

func TestProbeWoCWaitsForShortGateCooldown(t *testing.T) {
	const minimum = 30 * time.Millisecond
	var hits atomic.Int32
	policy := txsource.SourcePolicy{RatePerSec: 1000, Burst: 1, RequestTimeout: time.Second, CooldownMin: minimum, CooldownMax: time.Second}
	providers := wocProvidersWithPolicy(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}, policy)
	if _, err := providers.FetchWhatsOnChainTxInfo(context.Background(), statusTestTxID, ""); !errors.Is(err, txsource.ErrMiss) {
		t.Fatalf("priming error = %v, want miss", err)
	}
	f := NewProofFetcher(nil, slog.Default())
	f.SetProviders(providers)
	start := time.Now()
	answer := onlyWoCAnswerCtx(t, f, WithCooldownWait(context.Background()))
	if answer.Err != nil || answer.Found {
		t.Fatalf("answer %+v, want a usable not-found", answer)
	}
	if elapsed := time.Since(start); elapsed < minimum/2 || elapsed > 5*minimum {
		t.Fatalf("probe took %v, want about one short hold", elapsed)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

// Without WithCooldownWait (the wallet library's own status and merkle-path
// calls), even a short hold stays an immediate fault and makes no request.
func TestProbeWoCUnmarkedShortCooldownStaysFault(t *testing.T) {
	var hits atomic.Int32
	policy := txsource.SourcePolicy{RatePerSec: 1000, Burst: 1, RequestTimeout: time.Second, CooldownMin: time.Second, CooldownMax: time.Minute}
	providers := wocProvidersWithPolicy(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}, policy)
	if _, err := providers.FetchWhatsOnChainTxInfo(context.Background(), statusTestTxID, ""); !errors.Is(err, txsource.ErrMiss) {
		t.Fatalf("priming error = %v, want miss", err)
	}
	f := NewProofFetcher(nil, slog.Default())
	f.SetProviders(providers)
	start := time.Now()
	answer := onlyWoCAnswer(t, f)
	var refusal *txsource.GateRefusal
	if answer.Err == nil || answer.Found || !errors.As(answer.Err, &refusal) || !refusal.Cooldown {
		t.Fatalf("answer %+v, want the gate's cool-down refusal", answer)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("unmarked probe took %v, want no wait", elapsed)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1: the hold makes no request", got)
	}
}

func TestProbeWoCHungRequestIsBounded(t *testing.T) {
	started := make(chan struct{})
	f := wocProviderFetcherWithPolicy(t, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}, txsource.SourcePolicy{RatePerSec: 1000, Burst: 1, RequestTimeout: time.Minute, CooldownMin: time.Millisecond, CooldownMax: time.Second})
	start := time.Now()
	answer := onlyWoCAnswerCtx(t, f, WithCooldownWait(context.Background()))
	if answer.Err == nil || answer.Found {
		t.Fatalf("answer %+v, want bounded request fault", answer)
	}
	select {
	case <-started:
	default:
		t.Fatal("request did not start")
	}
	if elapsed := time.Since(start); elapsed < 29*time.Second || elapsed > 35*time.Second {
		t.Fatalf("probe took %v, want the 30 second request bound", elapsed)
	}
}

// R4: a WhatsOnChain reply over 1 MiB is a fault on both paths, never a
// truncated record. The reply is a valid record padded with whitespace, so
// its first 1 MiB would parse as found if it were truncated rather than
// refused. A reply of exactly 1 MiB is read whole.
func TestProbeWoCOversizeIsAFault(t *testing.T) {
	record := fmt.Sprintf(`{"txid":%q,"blockheight":900600}`, statusTestTxID)
	atLimit := record + strings.Repeat(" ", wocTxInfoLimit-len(record))
	overLimit := atLimit + " "
	for _, path := range []string{"provider list", "direct"} {
		fetcher := func(body string) *ProofFetcher {
			if path == "direct" {
				return wocOnly(t, probeHandler(http.StatusOK, body, nil))
			}
			return wocProviderFetcher(t, probeHandler(http.StatusOK, body, nil), "")
		}
		if answer := onlyWoCAnswer(t, fetcher(overLimit)); answer.Err == nil || answer.Found {
			t.Fatalf("%s: answer to a reply over 1 MiB %+v, want a fault", path, answer)
		}
		if answer := onlyWoCAnswer(t, fetcher(atLimit)); answer.Err != nil || !answer.Found {
			t.Fatalf("%s: answer to a reply of exactly 1 MiB %+v, want the record", path, answer)
		}
	}
}

// R4: FetchBEEFQuiet's upstream requests are bound to its ctx: a cancelled
// one makes no request.
func TestFetchBEEFQuietHonoursContext(t *testing.T) {
	var hits atomic.Int32
	f := wocProviderFetcher(t, probeHandler(http.StatusOK, `{}`, &hits), "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := f.FetchBEEFQuiet(ctx, statusTestTxID); !errors.Is(err, context.Canceled) {
		t.Fatalf("FetchBEEFQuiet error %v, want the cancellation", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("a cancelled FetchBEEFQuiet made %d request(s)", hits.Load())
	}
}
