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

func onlyWoCAnswer(t *testing.T, f *ProofFetcher) TxSourceAnswer {
	t.Helper()
	answers := f.ProbeTxSources(context.Background(), statusTestTxID)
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
