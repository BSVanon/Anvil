package v3engine

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestLookupHandler_AggregationBinary(t *testing.T) {
	url := newTestServer(t)
	const hashHex = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	tagged := buildUHRPTaggedBEEF(t, hashHex, "https://example.test/agg", "image/png", true)
	topicsJSON, _ := json.Marshal(tagged.Topics)
	req, _ := http.NewRequest(http.MethodPost, url+"/submit", bytes.NewReader(tagged.Beef))
	req.Header.Set("x-topics", string(topicsJSON))
	req.Header.Set("Content-Type", "application/octet-stream")
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatalf("seed submit: %v", err)
	} else {
		resp.Body.Close()
	}

	q, _ := json.Marshal(map[string]any{
		"service": topics.UHRPLookupServiceName,
		"query":   topics.UHRPLookupQuery{ContentHash: hashHex},
	})
	lookupReq, _ := http.NewRequest(http.MethodPost, url+"/lookup", bytes.NewReader(q))
	lookupReq.Header.Set("Content-Type", "application/json")
	lookupReq.Header.Set("x-aggregation", "yes")
	resp, err := (&http.Client{}).Do(lookupReq)
	if err != nil {
		t.Fatalf("POST /lookup with x-aggregation: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("expected Content-Type application/octet-stream, got %q", ct)
	}
	binBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	// Parse header: varint(count) — we seeded one entry.
	if len(binBody) < 1 {
		t.Fatalf("response too short")
	}
	count := uint64(binBody[0]) // single-byte varint when value < 0xfd
	if count != 1 {
		t.Fatalf("expected count=1, got %d (raw byte=0x%x)", count, binBody[0])
	}
	cursor := 1
	// Next 32 bytes: txid in DISPLAY (big-endian) order.
	if len(binBody) < cursor+32 {
		t.Fatalf("response truncated at txid")
	}
	txidBytes := binBody[cursor : cursor+32]
	cursor += 32
	// varint(outputIndex) — should be 0 (1-byte varint).
	if binBody[cursor] != 0 {
		t.Fatalf("expected outputIndex=0, got %d", binBody[cursor])
	}
	cursor++
	// varint(contextLen) — should be 0 in Go canonical.
	if binBody[cursor] != 0 {
		t.Fatalf("expected contextLen=0, got %d", binBody[cursor])
	}
	cursor++
	// Remainder is the aggregated BEEF.
	beefBlob := binBody[cursor:]
	if len(beefBlob) == 0 {
		t.Fatalf("aggregated BEEF missing")
	}
	// Byte-order regression: a canonical client (@bsv/sdk LookupResolver /
	// go-sdk facilitator) hex-encodes the 32 txid bytes and finds the tx in
	// the BEEF by that hex — which is the DISPLAY txid. So hex(txidBytes)
	// must locate the tx; if the bytes were internal/LE order it would not.
	aggBeef, err := transaction.NewBeefFromBytes(beefBlob)
	if err != nil {
		t.Fatalf("parse aggregated BEEF: %v", err)
	}
	gotTxidHex := hex.EncodeToString(txidBytes)
	if aggBeef.FindTransaction(gotTxidHex) == nil {
		t.Fatalf("txid %s (as written) not found in aggregated BEEF by display txid — wrong byte order", gotTxidHex)
	}
}

func TestListTopicManagersHandler(t *testing.T) {
	url := newTestServer(t)
	resp, err := http.Get(url + "/listTopicManagers")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var managers map[string]*overlay.MetaData
	if err := json.NewDecoder(resp.Body).Decode(&managers); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, want := range []string{
		topics.UHRPTopicName, topics.UMPTopicName, topics.IdentityTopicName,
		topics.KVStoreTopicName, topics.MessageBoxTopicName,
	} {
		if _, ok := managers[want]; !ok {
			t.Fatalf("missing topic %q in response: keys=%v", want, mapKeys(managers))
		}
	}
}

func TestListLookupServiceProvidersHandler(t *testing.T) {
	url := newTestServer(t)
	resp, err := http.Get(url + "/listLookupServiceProviders")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var services map[string]*overlay.MetaData
	if err := json.NewDecoder(resp.Body).Decode(&services); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, want := range []string{
		topics.UHRPLookupServiceName, topics.UMPLookupServiceName, topics.IdentityLookupServiceName,
		topics.KVStoreLookupServiceName, topics.MessageBoxLookupServiceName,
	} {
		if _, ok := services[want]; !ok {
			t.Fatalf("missing service %q in response", want)
		}
	}
}

func TestCanonicalRoutes_RegisterWithCORSMiddleware(t *testing.T) {
	eng, _ := newTestEngine(t)
	mux := http.NewServeMux()
	wrap := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Test-Wrapped", "yes")
			next(w, r)
		}
	}
	NewHandlers(eng).Register(mux, wrap)
	probes := []struct {
		method, path string
		body         []byte
		ctype        string
	}{
		{http.MethodGet, "/listTopicManagers", nil, ""},
		{http.MethodGet, "/listLookupServiceProviders", nil, ""},
		{http.MethodPost, "/submit", []byte{0x01}, "application/octet-stream"},
		{http.MethodPost, "/lookup", []byte(`{}`), "application/json"},
		{http.MethodPost, "/arc-ingest", []byte(`{}`), "application/json"},
		{http.MethodOptions, "/submit", nil, ""},
		{http.MethodOptions, "/lookup", nil, ""},
		{http.MethodOptions, "/arc-ingest", nil, ""},
	}
	for _, probe := range probes {
		req := httptest.NewRequest(probe.method, probe.path, bytes.NewReader(probe.body))
		if probe.ctype != "" {
			req.Header.Set("Content-Type", probe.ctype)
		}
		if probe.method == http.MethodPost && probe.path == "/submit" {
			req.Header.Set("x-topics", `["tm_uhrp"]`)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		got := response.Header().Get("X-Test-Wrapped")
		if got != "yes" {
			t.Fatalf("%s %s: middleware not applied", probe.method, probe.path)
		}
	}
}

func TestCanonicalRoutes_OptionsPreflight(t *testing.T) {
	eng, _ := newTestEngine(t)
	mux := http.NewServeMux()
	NewHandlers(eng).Register(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, path := range []string{"/submit", "/lookup", "/arc-ingest"} {
		t.Run(path, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodOptions, srv.URL+path, nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("OPTIONS %s: %v", path, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("OPTIONS %s: expected 200, got %d", path, resp.StatusCode)
			}
		})
	}
}
