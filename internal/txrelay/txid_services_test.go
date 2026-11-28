package txrelay

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTxIDServicesAcceptSuccessAndStandardizeEF(t *testing.T) {
	tests := []struct {
		kind       string
		path       string
		headerName string
		headerWant string
		jsonField  string
		answer     func(string) any
		status     int
	}{
		{BroadcasterWhatsOnChain, "/tx/raw", "Authorization", "secret", "txhex", func(txid string) any { return txid }, http.StatusOK},
		{BroadcasterBitails, "/tx/broadcast", "apikey", "secret", "raw", func(txid string) any { return map[string]string{"txid": txid} }, http.StatusCreated},
		{BroadcasterBananaBlocks, "/tx/broadcast", "Authorization", "Bearer secret", "rawtx", func(txid string) any {
			return map[string]any{"txid": strings.ToUpper(txid), "txStatus": "SEEN_ON_NETWORK", "accepted": true}
		}, http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.kind, func(t *testing.T) {
			tx := buildSpendableChildTx(t)
			ef, err := tx.EF()
			if err != nil {
				t.Fatal(err)
			}
			standardHex := hex.EncodeToString(tx.Bytes())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != test.path || r.Header.Get(test.headerName) != test.headerWant || r.Header.Get("Origin") != "" {
					t.Errorf("request path/headers = %s %v", r.URL.Path, r.Header)
				}
				body, _ := io.ReadAll(r.Body)
				var request map[string]string
				if json.Unmarshal(body, &request) != nil || request[test.jsonField] != standardHex {
					t.Errorf("request = %s, want %s=%s", body, test.jsonField, standardHex)
				}
				w.WriteHeader(test.status)
				_ = json.NewEncoder(w).Encode(test.answer(tx.TxID().String()))
			}))
			t.Cleanup(server.Close)
			response, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{Kind: test.kind, URL: server.URL, APIKey: "secret"}}).Submit(ef)
			if err != nil || response.TxID != tx.TxID().String() || response.Status != "SEEN_ON_NETWORK" {
				t.Fatalf("Submit = %+v, %v", response, err)
			}
		})
	}
}

func TestTxIDServiceMismatchIsAmbiguous(t *testing.T) {
	tx := buildSpendableChildTx(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(strings.Repeat("0", 64))
	}))
	t.Cleanup(server.Close)
	_, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{Kind: BroadcasterWhatsOnChain, URL: server.URL}}).Submit(tx.Bytes())
	var httpErr *ARCHTTPError
	if err == nil || errors.As(err, &httpErr) || !strings.Contains(err.Error(), "txid") {
		t.Fatalf("mismatch error = %v, ARCHTTP=%+v", err, httpErr)
	}
}

func TestTxIDServiceProbeErrorsAreAmbiguousAndWalkMovesOn(t *testing.T) {
	tests := []struct {
		kind   string
		status int
		body   string
	}{
		{BroadcasterWhatsOnChain, http.StatusBadRequest, `"unexpected response code 500: Missing inputs"`},
		{BroadcasterBitails, http.StatusCreated, `{"error":{"code":-25,"message":"missing-inputs"},"notice":"pruned"}`},
		{BroadcasterBananaBlocks, http.StatusServiceUnavailable, `{"error":"pending","txid":"abc","txStatus":"QUEUED","accepted":false}`},
	}
	for _, test := range tests {
		t.Run(test.kind, func(t *testing.T) {
			tx := buildSpendableChildTx(t)
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(first.Close)

			_, singleErr := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{Kind: test.kind, URL: first.URL}}).Submit(tx.Bytes())
			var httpErr *ARCHTTPError
			if singleErr == nil || errors.As(singleErr, &httpErr) {
				t.Fatalf("probe error = %v, ARCHTTP=%+v", singleErr, httpErr)
			}

			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
			}))
			t.Cleanup(second.Close)
			response, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
				{Kind: test.kind, URL: first.URL},
				{Kind: BroadcasterARC, URL: second.URL},
			}).Submit(tx.Bytes())
			if err != nil || response.Status != "SEEN_ON_NETWORK" {
				t.Fatalf("walk = %+v, %v", response, err)
			}
		})
	}
}

func TestBananaBlocksAmbiguous5xxCoolsDown(t *testing.T) {
	for _, test := range []struct {
		name     string
		status   int
		body     string
		wantHits int32
	}{
		{"pending", http.StatusServiceUnavailable, `{"accepted":false,"txStatus":"QUEUED"}`, 1},
		{"rate limited", http.StatusTooManyRequests, `{"error":"rate limit"}`, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx := buildSpendableChildTx(t)
			var firstHits atomic.Int32
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				firstHits.Add(1)
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(first.Close)
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
			}))
			t.Cleanup(second.Close)
			client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
				{Kind: BroadcasterBananaBlocks, URL: first.URL},
				{Kind: BroadcasterARC, URL: second.URL},
			})
			for i := 0; i < 2; i++ {
				if _, err := client.Submit(tx.Bytes()); err != nil {
					t.Fatal(err)
				}
			}
			if firstHits.Load() != test.wantHits {
				t.Fatalf("first hits = %d, want %d", firstHits.Load(), test.wantHits)
			}
		})
	}
}

func TestBitails201ErrorIsNotSuccess(t *testing.T) {
	tx := buildSpendableChildTx(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"txid":"` + tx.TxID().String() + `","error":{"code":-25,"message":"missing-inputs"}}`))
	}))
	t.Cleanup(server.Close)
	response, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{Kind: BroadcasterBitails, URL: server.URL}}).Submit(tx.Bytes())
	if err == nil || response != nil {
		t.Fatalf("Bitails 201 error = %+v, %v", response, err)
	}
}
