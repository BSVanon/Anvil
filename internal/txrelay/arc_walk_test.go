package txrelay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBroadcasterWalkStopsAtFirstAnswer(t *testing.T) {
	tx := buildSpendableChildTx(t)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(second.Close)
	var thirdHits atomic.Int32
	third := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		thirdHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(third.Close)
	response, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: first.URL},
		{Kind: BroadcasterARC, URL: second.URL},
		{Kind: BroadcasterARC, URL: third.URL},
	}).Submit(tx.Bytes())
	if err != nil || response.Status != "SEEN_ON_NETWORK" || thirdHits.Load() != 0 {
		t.Fatalf("Submit = %+v, %v, third hits=%d", response, err, thirdHits.Load())
	}
}

func TestARCRefusalStopsBroadcasterWalk(t *testing.T) {
	tx := buildSpendableChildTx(t)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(465) }))
	t.Cleanup(first.Close)
	var secondHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(second.Close)
	_, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: first.URL}, {Kind: BroadcasterARC, URL: second.URL},
	}).Submit(tx.Bytes())
	var httpErr *ARCHTTPError
	if !errors.As(err, &httpErr) || !httpErr.Refused() || secondHits.Load() != 0 {
		t.Fatalf("Submit error=%v HTTP=%+v second hits=%d", err, httpErr, secondHits.Load())
	}
}

func TestBroadcasterWalkStopsWhenContextEndsAfterFailure(t *testing.T) {
	tx := buildSpendableChildTx(t)
	ctx, cancel := context.WithCancel(context.Background())
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(first.Close)
	var secondHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(second.Close)
	_, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: first.URL}, {Kind: BroadcasterARC, URL: second.URL},
	}).SubmitContext(ctx, tx.Bytes())
	if err == nil || secondHits.Load() != 0 {
		t.Fatalf("SubmitContext error=%v second hits=%d", err, secondHits.Load())
	}
}

func TestBroadcasterAllFailedWrapsOnlyLastError(t *testing.T) {
	tx := buildSpendableChildTx(t)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	t.Cleanup(first.Close)
	last := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`"Missing inputs"`))
	}))
	t.Cleanup(last.Close)
	_, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: first.URL},
		{Kind: BroadcasterWhatsOnChain, URL: last.URL},
	}).Submit(tx.Bytes())
	var httpErr *ARCHTTPError
	if err == nil || errors.As(err, &httpErr) {
		t.Fatalf("all-failed error=%v unexpectedly exposes earlier ARCHTTP=%+v", err, httpErr)
	}
	if !strings.Contains(err.Error(), endpointHost(BroadcasterEndpoint{URL: first.URL})) || !strings.Contains(err.Error(), endpointHost(BroadcasterEndpoint{URL: last.URL})) {
		t.Fatalf("all-failed summary omitted hosts: %v", err)
	}
}

func TestLongContextCutoffStartsCooldown(t *testing.T) {
	oldGrace := broadcasterContextGrace
	broadcasterContextGrace = 20 * time.Millisecond
	t.Cleanup(func() { broadcasterContextGrace = oldGrace })
	tx := buildSpendableChildTx(t)
	var firstHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body) // read to the end, so the server sees the client go
		<-r.Context().Done()
	}))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(second.Close)
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: first.URL}, {Kind: BroadcasterARC, URL: second.URL},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := client.SubmitContext(ctx, tx.Bytes()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cutoff error=%v, want deadline", err)
	}
	response, err := client.Submit(tx.Bytes())
	if err != nil || response.Status != "SEEN_ON_NETWORK" || firstHits.Load() != 1 {
		t.Fatalf("second submit=%+v, %v first hits=%d", response, err, firstHits.Load())
	}
}

func TestAllCoolingEndpointsAreStillTried(t *testing.T) {
	tx := buildSpendableChildTx(t)
	var hits [2]atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits[0].Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits[1].Add(1)
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(second.Close)
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: first.URL}, {Kind: BroadcasterARC, URL: second.URL},
	})
	client.cooldowns[0] = time.Now().Add(time.Minute)
	client.cooldowns[1] = time.Now().Add(time.Minute)
	if _, err := client.Submit(tx.Bytes()); err != nil {
		t.Fatal(err)
	}
	if hits[0].Load() != 1 || hits[1].Load() != 1 {
		t.Fatalf("cooling endpoint hits=%d/%d, want 1/1", hits[0].Load(), hits[1].Load())
	}
}

func TestTxIDMismatchMovesToNextEndpoint(t *testing.T) {
	tx := buildSpendableChildTx(t)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: strings.Repeat("0", 64), Status: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: tx.TxID().String(), Status: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(second.Close)
	response, err := NewARCClientFromBroadcasters([]BroadcasterEndpoint{
		{Kind: BroadcasterARC, URL: first.URL}, {Kind: BroadcasterARC, URL: second.URL},
	}).Submit(tx.Bytes())
	if err != nil || response.TxID != tx.TxID().String() {
		t.Fatalf("Submit=%+v, %v", response, err)
	}
}

func TestConcurrentBroadcasterSubmits(t *testing.T) {
	client, raw, txid := mutationClient(t,
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://first.example"},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: "https://second.example"},
	)
	client.client.Transport = mutationRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "first.example" {
			return mutationResponse(http.StatusServiceUnavailable, `{}`), nil
		}
		return mutationResponse(http.StatusOK, `{"txid":"`+txid+`","txStatus":"SEEN_ON_NETWORK"}`), nil
	})
	var group sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < cap(errs); i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := client.Submit(raw)
			errs <- err
		}()
	}
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestQueryStatusNeedsLifecycleEndpoint(t *testing.T) {
	client := NewARCClientFromBroadcasters([]BroadcasterEndpoint{{Kind: BroadcasterBitails, URL: "https://example.com"}})
	if _, err := client.QueryStatus(fixedStatusTxID); err == nil || !strings.Contains(err.Error(), "no arc or bsv-broadcaster") {
		t.Fatalf("QueryStatus error=%v", err)
	}
}

func TestARCCooldownLogsFixedReasonAndStatus(t *testing.T) {
	for _, tc := range []struct {
		input, reason, status string
	}{
		{"transport error", "transport error", "unknown"},
		{"request timeout", "request timeout", "unknown"},
		{"response read error", "response read error", "unknown"},
		{"caller context ended after a long attempt", "caller context ended after a long attempt", "unknown"},
		{"status context ended after a long attempt", "status context ended after a long attempt", "unknown"},
		{"HTTP 429", "HTTP", "429"},
		{"HTTP 500", "HTTP", "500"},
		{"HTTP 502", "HTTP", "502"},
		{"HTTP 503", "HTTP", "503"},
		{"HTTP 504", "HTTP", "504"},
		{"HTTP 567", "HTTP", "5xx"},
		{"HTTP 599", "HTTP", "5xx"},
		{"HTTP 499", "unknown", "unknown"},
		{"HTTP 600", "unknown", "unknown"},
		{"HTTP private-cooldown-marker", "unknown", "unknown"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var logs strings.Builder
			client := &ARCClient{
				logger:    slog.New(slog.NewJSONHandler(&logs, nil)),
				opts:      Options{Cooldown: time.Minute},
				cooldowns: make(map[int]time.Time),
			}
			client.startCooldown(0, tc.input)
			client.startCooldown(0, tc.input)
			if !client.cooldowns[0].After(time.Now()) {
				t.Fatal("broadcaster did not cool down")
			}
			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			if len(lines) != 1 {
				t.Fatalf("expected one cooldown warning, got %q", logs.String())
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
				t.Fatal(err)
			}
			delete(record, "time")
			if len(record) != 5 || record["level"] != "WARN" || record["msg"] != "broadcaster cooling down" ||
				record["provider_index"] != float64(1) || record["reason"] != tc.reason || record["http_status"] != tc.status {
				t.Errorf("cooldown fields = %v, want reason %q and HTTP status %q", record, tc.reason, tc.status)
			}
		})
	}
}
