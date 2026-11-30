package txrelay

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestBananaBlocksNativeContract(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	standard := hex.EncodeToString(makeSubmitInput(ef).standard)
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus string
		wantError  bool
	}{
		{"accepted seen", 200, `{"txid":"` + txid + `","txStatus":"SEEN_ON_NETWORK","accepted":true}`, "SEEN_ON_NETWORK", false},
		{"accepted mined", 200, `{"txid":"` + txid + `","txStatus":"MINED","accepted":true}`, "MINED", false},
		{"queued", 200, `{"txid":"` + txid + `","txStatus":"QUEUED","accepted":false}`, "", true},
		{"queued despite accepted", 200, `{"txid":"` + txid + `","txStatus":"QUEUED","accepted":true}`, "QUEUED", false},
		{"accepted false", 200, `{"txid":"` + txid + `","txStatus":"SEEN_ON_NETWORK","accepted":false}`, "", true},
		{"unbound acceptance", 200, `{"txid":"` + strings.Repeat("0", 64) + `","txStatus":"SEEN_ON_NETWORK","accepted":true}`, "", true},
		{"provider refusal", 200, `{"txid":"` + txid + `","txStatus":"REJECTED","accepted":false}`, "REJECTED", false},
		{"unbound refusal", 200, `{"txid":"` + strings.Repeat("0", 64) + `","txStatus":"REJECTED","accepted":false}`, "", true},
		{"status code refusal", 200, `{"txid":"` + txid + `","status":465,"error":"fee too low","accepted":false}`, "", true},
		{"method not allowed", 405, `method not allowed`, "", true},
		{"rate limited", 429, `{"error":"broadcast rate limit exceeded"}`, "", true},
		{"service unavailable", 503, `{"error":"broadcast service unavailable"}`, "", true},
		{"too large", 413, `{"error":"split it","max_batch_txs":1}`, "", true},
		{"malformed", 200, `{`, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			client := fixClient(BroadcasterEndpoint{Kind: BroadcasterBananaBlocks, URL: "https://banana.invalid", APIKey: "key"}, func(req *http.Request) (*http.Response, error) {
				called = true
				if req.Method != http.MethodPost || req.URL.Path != "/tx/broadcast" || req.Header.Get("Authorization") != "Bearer key" || req.Header.Get("Content-Type") != "application/json" {
					t.Fatalf("request = %s %s %v", req.Method, req.URL.Path, req.Header)
				}
				var body map[string]string
				if json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 1 || body["rawtx"] != standard {
					t.Fatalf("request body = %#v, want rawtx standard bytes", body)
				}
				return fixResponse(tc.status, tc.body), nil
			})
			response, err := client.Submit(ef)
			if !called {
				t.Fatal("transport was not called")
			}
			if tc.wantError {
				if err == nil || response != nil {
					t.Fatalf("Submit = %+v, %v; want ambiguous failure", response, err)
				}
				return
			}
			if err != nil || response == nil || response.TxID != txid || response.Status != tc.wantStatus {
				t.Fatalf("Submit = %+v, %v; want %s", response, err, tc.wantStatus)
			}
		})
	}
}

func TestBananaBlocksOversizedResponseIsAmbiguous(t *testing.T) {
	ef, _ := testEFAndTxID(t)
	client := fixClient(BroadcasterEndpoint{Kind: BroadcasterBananaBlocks, URL: "https://banana.invalid"}, func(*http.Request) (*http.Response, error) {
		response := fixResponse(http.StatusOK, string(bytes.Repeat([]byte{'x'}, maxBroadcasterResponse+1)))
		response.ContentLength = maxBroadcasterResponse + 1
		return response, nil
	})
	if response, err := client.Submit(ef); err == nil || response != nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("oversized Submit = %+v, %v", response, err)
	}
}

func TestWhatsOnChainAlreadyKnownIsBoundAcceptance(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	for _, body := range []string{"Already In The Mempool", "Txn-AlReAdY-KnOwN", "already in mempool"} {
		t.Run(body, func(t *testing.T) {
			client := fixClient(BroadcasterEndpoint{Kind: BroadcasterWhatsOnChain, URL: "https://woc.invalid"}, func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusBadRequest, body), nil
			})
			response, err := client.Submit(ef)
			if err == nil || response != nil || !IsDuplicateSubmit(response, err) {
				t.Fatalf("txid-less duplicate Submit = %+v, %v", response, err)
			}
		})
	}
	bound := fixClient(BroadcasterEndpoint{Kind: BroadcasterWhatsOnChain, URL: "https://woc.invalid"}, func(*http.Request) (*http.Response, error) {
		return fixResponse(http.StatusBadRequest, `{"txid":"`+txid+`","description":"already in mempool"}`), nil
	})
	if response, err := bound.Submit(ef); err != nil || response == nil || response.TxID != txid || response.Status != "SEEN_ON_NETWORK" {
		t.Fatalf("bound duplicate Submit = %+v, %v", response, err)
	}
	client := fixClient(BroadcasterEndpoint{Kind: BroadcasterWhatsOnChain, URL: "https://woc.invalid"}, func(*http.Request) (*http.Response, error) {
		return fixResponse(http.StatusBadRequest, "txn-mempool-conflict"), nil
	})
	if response, err := client.Submit(ef); err == nil || response != nil || !strings.Contains(err.Error(), "txn-mempool-conflict") {
		t.Fatalf("conflict Submit = %+v, %v", response, err)
	}
}

func TestBitailsAlreadyKnownContract(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	tests := []struct {
		name, body string
		wantError  bool
	}{
		{"number", `{"error":{"code":-27,"message":"already known"}}`, true},
		{"string", `{"txid":"` + strings.ToUpper(txid) + `","error":{"code":"-27"}}`, false},
		{"minus 26", `{"txid":"` + txid + `","error":{"code":-26}}`, true},
		{"mismatch", `{"txid":"` + strings.Repeat("0", 64) + `","error":{"code":-27}}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := fixClient(BroadcasterEndpoint{Kind: BroadcasterBitails, URL: "https://bitails.invalid"}, func(*http.Request) (*http.Response, error) {
				return fixResponse(http.StatusCreated, tc.body), nil
			})
			response, err := client.Submit(ef)
			if tc.wantError {
				if err == nil || response != nil {
					t.Fatalf("Submit = %+v, %v", response, err)
				}
				if tc.name == "mismatch" && !strings.Contains(err.Error(), "txid") {
					t.Fatalf("mismatch error = %v", err)
				}
				return
			}
			if err != nil || response == nil || response.TxID != txid || response.Status != "SEEN_ON_NETWORK" {
				t.Fatalf("Submit = %+v, %v", response, err)
			}
		})
	}
}

func TestWalkAcceptsWhatsOnChainAlreadyKnownAfterAmbiguous(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterBananaBlocks, URL: "https://banana.invalid"},
		{Kind: BroadcasterWhatsOnChain, URL: "https://woc.invalid"},
	})
	client.client.Transport = fixTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "banana.invalid" {
			return fixResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"QUEUED","accepted":true}`), nil
		}
		return fixResponse(http.StatusBadRequest, "already in the mempool"), nil
	})
	response, err := client.Submit(ef)
	if err != nil || response == nil || response.TxID != txid || response.Status != "QUEUED" {
		t.Fatalf("walk = %+v, %v", response, err)
	}
}
