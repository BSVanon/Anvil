package spv

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

const statusTestTxID = "1111111111111111111111111111111111111111111111111111111111111111"

type statusRoundTripper func(*http.Request) (*http.Response, error)

func (f statusRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// wocOnly builds a ProofFetcher with no ARC client (WoC-only) pointed at a mock.
func wocOnly(t *testing.T, handler http.HandlerFunc) *ProofFetcher {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	f := NewProofFetcher(nil, slog.Default())
	f.SetBaseURL(srv.URL)
	return f
}

func TestTxStatusMined(t *testing.T) {
	f := wocOnly(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"blockheight":900100}`))
	})
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !st.Found || !st.Mined || st.BlockHeight != 900100 {
		t.Fatalf("got %+v, want Found+Mined+BlockHeight=900100", st)
	}
	if st.Status != "MINED" || st.Source != BEEFSourceWoC {
		t.Fatalf("got status=%q source=%q, want MINED/woc", st.Status, st.Source)
	}
}

func TestTxStatusMempoolUnconfirmed(t *testing.T) {
	f := wocOnly(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"blockheight":0}`))
	})
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !st.Found || st.Mined || st.BlockHeight != 0 {
		t.Fatalf("got %+v, want Found + !Mined", st)
	}
	if st.Status != "SEEN_ON_NETWORK" || st.Source != BEEFSourceWoC {
		t.Fatalf("got status=%q source=%q, want SEEN_ON_NETWORK/woc", st.Status, st.Source)
	}
}

func TestTxStatusWoCBlockEvidence(t *testing.T) {
	for _, test := range []struct {
		name, response string
	}{
		{name: "block hash", response: `{"blockheight":0,"blockhash":"0000000000000001"}`},
		{name: "confirmations", response: `{"blockheight":0,"confirmations":3}`},
		{name: "out-of-range height", response: `{"blockheight":4294967296}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := NewProofFetcher(nil, slog.Default())
			f.SetBaseURL("https://woc.invalid")
			f.httpClient = &http.Client{Transport: statusRoundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(test.response)),
				}, nil
			})}
			status, err := f.TxStatus(statusTestTxID)
			if err != nil {
				t.Fatal(err)
			}
			if !status.Found || status.Mined || status.BlockHeight != 0 || !status.BlockEvidence || status.Status != "SEEN_ON_NETWORK" || status.Source != BEEFSourceWoC {
				t.Fatalf("WoC %s response lost block evidence: %+v", test.name, status)
			}
		})
	}
}

func TestTxStatusNotFoundIsNotAnError(t *testing.T) {
	f := wocOnly(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("404 should be a clean not-found, not an error: %v", err)
	}
	if st.Found {
		t.Fatalf("got Found=true, want not found")
	}
}

func TestTxStatusUpstreamErrorPropagates(t *testing.T) {
	f := wocOnly(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := f.TxStatus(statusTestTxID)
	if err == nil {
		t.Fatal("a 5xx upstream must surface as an error (caller emits 502), not not-found")
	}
}

// fetcherWithARC wires both a mock ARC and a mock WoC so the ARC-first/WoC-fallback
// branch can be exercised directly.
func fetcherWithARC(t *testing.T, arc, woc http.HandlerFunc) *ProofFetcher {
	t.Helper()
	arcSrv := httptest.NewServer(arc)
	t.Cleanup(arcSrv.Close)
	wocSrv := httptest.NewServer(woc)
	t.Cleanup(wocSrv.Close)
	f := NewProofFetcher(txrelay.NewARCClient(arcSrv.URL, ""), slog.Default())
	f.SetBaseURL(wocSrv.URL)
	return f
}

// When ARC answers, TxStatus uses it and never touches WoC.
func TestTxStatusARCFirstShortCircuitsWoC(t *testing.T) {
	f := fetcherWithARC(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"txid":"` + statusTestTxID + `","txStatus":"MINED","blockHeight":900200}`))
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Error("WoC must not be called when ARC answers")
			w.WriteHeader(http.StatusInternalServerError)
		},
	)
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !st.Found || !st.Mined || st.BlockHeight != 900200 {
		t.Fatalf("got %+v, want ARC's Found+Mined+BlockHeight=900200", st)
	}
	if st.Status != "MINED" || st.Source != BEEFSourceARC {
		t.Fatalf("got status=%q source=%q, want MINED/arc", st.Status, st.Source)
	}
}

// A non-MINED ARC status (e.g. a double-spend flag) is passed through verbatim,
// not flattened to a bool — this is why we adopted the canonical txStatus field.
func TestTxStatusARCStatusPassthrough(t *testing.T) {
	f := fetcherWithARC(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"txid":"` + statusTestTxID + `","txStatus":"DOUBLE_SPEND_ATTEMPTED"}`))
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Error("WoC must not be called when ARC answers")
		},
	)
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Status != "DOUBLE_SPEND_ATTEMPTED" || st.Mined || st.Source != BEEFSourceARC {
		t.Fatalf("got %+v, want DOUBLE_SPEND_ATTEMPTED passthrough, unmined, source=arc", st)
	}
}

// When ARC errors (outage or unknown tx), TxStatus falls back to WoC.
func TestTxStatusARCErrorFallsBackToWoC(t *testing.T) {
	f := fetcherWithARC(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError) // ARC down / unknown
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"blockheight":900300}`))
		},
	)
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !st.Found || !st.Mined || st.BlockHeight != 900300 {
		t.Fatalf("got %+v, want WoC fallback Found+Mined+BlockHeight=900300", st)
	}
	if st.Source != BEEFSourceWoC {
		t.Fatalf("got source=%q, want woc (fallback)", st.Source)
	}
}

// A stale-block ARC status carries a blockHeight but is NOT an active-chain
// confirmation — it must not report mined, and blockHeight must be suppressed so
// the handler yields 0 confirmations.
func TestTxStatusStaleBlockNotConfirmed(t *testing.T) {
	f := fetcherWithARC(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"txid":"` + statusTestTxID + `","txStatus":"MINED_IN_STALE_BLOCK","blockHeight":900500}`))
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Error("WoC must not be called when ARC answers")
		},
	)
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Mined {
		t.Fatalf("MINED_IN_STALE_BLOCK must not be treated as mined (got %+v)", st)
	}
	if st.BlockHeight != 0 {
		t.Fatalf("blockHeight must be 0 for a non-active-chain status, got %d", st.BlockHeight)
	}
	if st.Status != "MINED_IN_STALE_BLOCK" {
		t.Fatalf("txStatus must pass through verbatim, got %q", st.Status)
	}
}

// ARC MINED without a block height (absent JSON ⇒ blockHeight 0) cannot yield a
// real confirmation count, so it must NOT be treated as mined — otherwise the
// handler would emit confirmations = currentHeight+1.
func TestTxStatusMinedWithoutHeightNotConfirmed(t *testing.T) {
	f := fetcherWithARC(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"txid":"` + statusTestTxID + `","txStatus":"MINED"}`)) // no blockHeight
		},
		func(w http.ResponseWriter, r *http.Request) {
			t.Error("WoC must not be called when ARC answers")
		},
	)
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if st.Mined {
		t.Fatalf("MINED without a height must not be treated as mined (got %+v)", st)
	}
	if st.BlockHeight != 0 {
		t.Fatalf("blockHeight must be 0, got %d", st.BlockHeight)
	}
	if st.Status != "MINED" {
		t.Fatalf("txStatus must pass through, got %q", st.Status)
	}
}

// TestTxStatusLifecycleHeightWithoutStatusFallsBack is a loopback regression:
// a lifecycle 200 with a height but no txStatus is not a found/mined answer.
func TestTxStatusLifecycleHeightWithoutStatusFallsBack(t *testing.T) {
	f := fetcherWithARC(t,
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"txid":"` + statusTestTxID + `","blockHeight":900600}`))
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		},
	)
	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Found || st.Mined || st.BlockHeight != 0 {
		t.Fatalf("status-less lifecycle height became found/mined: %+v", st)
	}
}

// An ARC answer naming a block on an otherwise unmined status keeps that
// evidence for the spend verifier, without changing the public fields.
func TestTxStatusARCBlockEvidence(t *testing.T) {
	for name, body := range map[string]string{
		"hash":   `{"txid":"` + statusTestTxID + `","txStatus":"SEEN_ON_NETWORK","blockHash":"00000000000000000000000000000000000000000000000000000000000000aa"}`,
		"height": `{"txid":"` + statusTestTxID + `","txStatus":"SEEN_ON_NETWORK","blockHeight":600000}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := fetcherWithARC(t,
				func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(body))
				},
				func(w http.ResponseWriter, r *http.Request) { t.Error("WoC must not be called when ARC answers") },
			)
			st, err := f.TxStatus(statusTestTxID)
			if err != nil {
				t.Fatal(err)
			}
			if !st.BlockEvidence || !st.Found || st.Mined || st.BlockHeight != 0 || st.Status != "SEEN_ON_NETWORK" || st.Source != BEEFSourceARC {
				t.Fatalf("got %+v, want block evidence with the public fields unmined", st)
			}
		})
	}
}
