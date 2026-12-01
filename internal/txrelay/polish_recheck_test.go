package txrelay

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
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
	}{
		{
			name: "transport failure is not rejected",
			transport: func(*http.Request) (*http.Response, error) {
				return nil, errors.New("upstream unavailable")
			},
			wantMessage: "ARC propagation not final (admission unaffected)",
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
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			client := fixClient(BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://arc.invalid"}, tc.transport)
			client.opts = Options{WalkTimeout: time.Minute}.normalized()
			adapter := NewSDKBroadcasterWithLogger(NewBroadcaster(NewMempool(), client, logger), logger)
			sdkPropagationJob{adapter: adapter, wire: ef, txid: txid, bound: client.opts.WalkTimeout}.run()
			got := logs.String()
			if !strings.Contains(got, tc.wantMessage) {
				t.Fatalf("log = %q, want %q", got, tc.wantMessage)
			}
			if tc.wantMessage != "ARC rejected tx (admission unaffected)" && strings.Contains(got, "ARC rejected tx") {
				t.Fatalf("ambiguous propagation logged as rejected: %q", got)
			}
		})
	}
}
