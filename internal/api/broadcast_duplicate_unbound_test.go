package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/txrelay"
)

func TestBroadcastTxIDLessDuplicateProbeFailureIsNotSuccess(t *testing.T) {
	tests := []struct {
		name, kind, body string
		status           int
	}{
		{"WhatsOnChain 257", txrelay.BroadcasterWhatsOnChain, `{"code":257}`, http.StatusBadRequest},
		{"Bitails minus 27", txrelay.BroadcasterBitails, `{"error":{"code":-27}}`, http.StatusCreated},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			original := http.DefaultTransport
			http.DefaultTransport = paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return recoveryHTTPResponse(test.status, test.body), nil
			})
			t.Cleanup(func() { http.DefaultTransport = original })
			arc := txrelay.NewARCClientFromBroadcasters([]txrelay.BroadcasterEndpoint{{
				Kind: test.kind, URL: "http://broadcast-duplicate.test",
			}})
			arc.SetStatusInfoFetcher(func(context.Context, string) ([]byte, error) {
				return nil, errors.New("status unavailable")
			})
			srv := testServerWithARC(t, "http://unused.test")
			srv.broadcaster = txrelay.NewBroadcaster(txrelay.NewMempool(), arc, slog.Default())
			beef := buildValidBEEF(t)
			req := httptest.NewRequest(http.MethodPost, "/broadcast?arc=true", bytes.NewReader(beef))
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/octet-stream")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)

			var response BroadcastResponse
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil {
				t.Fatalf("broadcast = %d %s", w.Code, w.Body.String())
			}
			if response.Status == BroadcastStatusPropagated || response.ARC == nil ||
				response.ARC.AlreadyKnown || response.ARC.TxStatus == "SEEN_ON_NETWORK" {
				t.Fatalf("txid-less duplicate became success: %+v", response)
			}
		})
	}
}
