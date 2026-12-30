package txrelay

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestSanitizeRemoteTextRedactsOverlappingAndMarkerKeys(t *testing.T) {
	tests := []struct {
		name, raw string
		keys      []string
		want      string
	}{
		{"prefix", "secret-suffix secret", []string{"secret", "secret-suffix"}, "[redacted] [redacted]"},
		{"suffix", "secret-suffix suffix", []string{"suffix", "secret-suffix"}, "[redacted] [redacted]"},
		{"duplicates", "same-key", []string{"same-key", "same-key"}, "[redacted]"},
		{"equal length", "alpha bravo", []string{"alpha", "bravo"}, "[redacted] [redacted]"},
		{"marker substring", "dact", []string{"dact"}, "[redacted]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			endpoints := make([]BroadcasterEndpoint, len(tc.keys))
			for i, key := range tc.keys {
				endpoints[i] = BroadcasterEndpoint{APIKey: key}
			}
			got := NewARCClientFromBroadcasters(endpoints).sanitizeRemoteText([]byte(tc.raw))
			if got != tc.want {
				t.Fatalf("sanitize = %q, want %q", got, tc.want)
			}
			for _, key := range tc.keys {
				if strings.Contains(strings.ReplaceAll(got, "[redacted]", ""), key) {
					t.Fatalf("sanitize left configured key %q in %q", key, got)
				}
			}
		})
	}
}

func TestSDKPropagationLogsOnlyRejectedResultsAsRejected(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	tests := []struct {
		name        string
		transport   fixTransport
		wantMessage string
		wantReason  string
	}{
		{
			name: "transport failure is not rejected",
			transport: func(*http.Request) (*http.Response, error) {
				return nil, errors.New("private-upstream-marker")
			},
			wantMessage: "ARC propagation not final (admission unaffected)",
			wantReason:  "ARC transport failed",
		},
		{
			name: "double spend conflict",
			transport: func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"DOUBLE_SPEND_ATTEMPTED","txStatusMsg":"private-upstream-marker"}`), nil
			},
			wantMessage: "ARC propagation not final (admission unaffected)",
			wantReason:  "ARC reported a double spend attempt",
		},
		{
			name: "pending result",
			transport: func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"RECEIVED","txStatusMsg":"private-upstream-marker"}`), nil
			},
			wantMessage: "ARC propagation not final (admission unaffected)",
			wantReason:  "ARC propagation pending",
		},
		{
			name: "rejected result remains rejected",
			transport: func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"REJECTED","txStatusMsg":"no fee"}`), nil
			},
			wantMessage: "ARC rejected tx (admission unaffected)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			client := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, tc.transport)
			client.opts = Options{WalkTimeout: time.Minute}.normalized()
			adapter := NewSDKBroadcasterWithLogger(NewBroadcaster(NewMempool(), client, logger), logger)
			sdkPropagationJob{adapter: adapter, wire: ef, bound: client.opts.WalkTimeout}.run()
			got := logs.String()
			if !strings.Contains(got, tc.wantMessage) {
				t.Fatalf("log = %q, want %q", got, tc.wantMessage)
			}
			if tc.wantReason != "" && !strings.Contains(got, `"reason":"`+tc.wantReason+`"`) {
				t.Errorf("log = %q, want reason %q", got, tc.wantReason)
			}
			for _, private := range []string{txid, "private-upstream-marker", `"txid":`, `"status":`, `"message":`} {
				if strings.Contains(got, private) {
					t.Fatalf("propagation log exposed transaction or upstream detail: %q", got)
				}
			}
			if tc.wantMessage != "ARC rejected tx (admission unaffected)" && strings.Contains(got, "ARC rejected tx") {
				t.Fatalf("ambiguous propagation logged as rejected: %q", got)
			}
		})
	}
}

func TestRawFallbackLogsMissingPreviousOutput(t *testing.T) {
	tx, err := transaction.NewTransactionFromBytes(buildSpendableChildTx(t).Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"direct", "sdk"} {
		t.Run(entry, func(t *testing.T) {
			f, err := os.Create(filepath.Join(t.TempDir(), "log"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			logger := slog.New(slog.NewJSONHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug}))
			client := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusOK, `{"txid":"`+tx.TxID().String()+`","txStatus":"SEEN_ON_NETWORK"}`), nil
			})
			b := NewBroadcaster(NewMempool(), client, logger)
			if entry == "direct" {
				if got, err := b.BroadcastToARCTx(tx); err != nil || !got.Accepted {
					t.Fatalf("direct broadcast = %v, %v", got, err)
				}
			} else if got, failure := NewSDKBroadcasterWithLogger(b, logger).Broadcast(tx); failure != nil || got == nil {
				t.Fatalf("SDK broadcast = %v, %v", got, failure)
			}
			logged, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(logged, []byte(`"reason":"'PreviousTx' not supplied"`)) {
				t.Errorf("raw fallback log = %s", logged)
			}
		})
	}
}
