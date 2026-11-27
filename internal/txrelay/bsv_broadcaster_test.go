package txrelay

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testEFAndTxID(t *testing.T) ([]byte, string) {
	t.Helper()
	tx := buildSpendableChildTx(t)
	ef, err := tx.EF()
	if err != nil {
		t.Fatal(err)
	}
	return ef, tx.TxID().String()
}

func bsvClient(endpoints ...BroadcasterEndpoint) *ARCClient {
	return NewARCClientFromBroadcasters(endpoints)
}

func TestBSVBroadcasterFinal202DoesNotPoll(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
		}
		if r.URL.Path != "/tx" || r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("unexpected request: %s %s headers=%v", r.Method, r.URL.Path, r.Header)
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(bsvSubmitResponse{TxID: txid, Status: 202, TxStatus: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(server.Close)
	client := bsvClient(BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: server.URL, APIKey: "key"})
	response, err := client.Submit(ef)
	if err != nil || response.Status != "SEEN_ON_NETWORK" || gets.Load() != 0 {
		t.Fatalf("Submit = %+v, %v, GETs=%d", response, err, gets.Load())
	}
}

func TestBSVBroadcasterPollMapsSeenMultipleNodes(t *testing.T) {
	oldInterval, oldWindow := bsvPollInterval, bsvPollWindow
	bsvPollInterval, bsvPollWindow = time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { bsvPollInterval, bsvPollWindow = oldInterval, oldWindow })
	ef, txid := testEFAndTxID(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(bsvSubmitResponse{TxID: txid, Status: 202, TxStatus: "RECEIVED"})
			return
		}
		_ = json.NewEncoder(w).Encode(bsvTransactionStatus{TxID: txid, TxStatus: "SEEN_MULTIPLE_NODES"})
	}))
	t.Cleanup(server.Close)
	response, err := bsvClient(BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: server.URL}).Submit(ef)
	if err != nil || response.Status != "SEEN_ON_NETWORK" {
		t.Fatalf("Submit = %+v, %v", response, err)
	}
}

func TestBSVBroadcasterPollReturnsLastNonFinalStatus(t *testing.T) {
	oldInterval, oldWindow := bsvPollInterval, bsvPollWindow
	bsvPollInterval, bsvPollWindow = 2*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { bsvPollInterval, bsvPollWindow = oldInterval, oldWindow })
	ef, txid := testEFAndTxID(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(bsvSubmitResponse{TxID: txid, Status: 202, TxStatus: "RECEIVED"})
			return
		}
		_ = json.NewEncoder(w).Encode(bsvTransactionStatus{TxID: txid, TxStatus: "SENT_TO_NETWORK", BlockHeight: 7})
	}))
	t.Cleanup(server.Close)
	response, err := bsvClient(BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: server.URL}).Submit(ef)
	if err != nil || response.Status != "SENT_TO_NETWORK" || response.BlockHeight != 7 {
		t.Fatalf("Submit = %+v, %v", response, err)
	}
}

func TestBSVBroadcasterRefusalStopsWalk(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"status":465,"error":"fee","txid":"` + txid + `"}`))
	}))
	t.Cleanup(first.Close)
	var secondHits atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(second.Close)
	client := bsvClient(
		BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: first.URL},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: second.URL},
	)
	_, err := client.Submit(ef)
	var httpErr *ARCHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 465 || secondHits.Load() != 0 {
		t.Fatalf("Submit error = %v, HTTP=%+v, second hits=%d", err, httpErr, secondHits.Load())
	}
}

func TestBSVBroadcasterNonVerdict400MovesOn(t *testing.T) {
	for _, body := range []string{`{"status":460,"error":"format"}`, `{"error":"bad request"}`, `{"status":465,"error":"fee"}`} {
		t.Run(body, func(t *testing.T) {
			ef, txid := testEFAndTxID(t)
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(first.Close)
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
			}))
			t.Cleanup(second.Close)
			response, err := bsvClient(
				BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: first.URL},
				BroadcasterEndpoint{Kind: BroadcasterARC, URL: second.URL},
			).Submit(ef)
			if err != nil || response.Status != "SEEN_ON_NETWORK" {
				t.Fatalf("Submit = %+v, %v", response, err)
			}
		})
	}
}

func TestBSVBroadcaster503MovesOnAndCoolsDown(t *testing.T) {
	ef, txid := testEFAndTxID(t)
	var firstHits, secondHits atomic.Int32
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: txid, Status: "SEEN_ON_NETWORK"})
	}))
	t.Cleanup(second.Close)
	client := bsvClient(
		BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: first.URL},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: second.URL},
	)
	for i := 0; i < 2; i++ {
		if _, err := client.Submit(ef); err != nil {
			t.Fatal(err)
		}
	}
	if firstHits.Load() != 1 || secondHits.Load() != 2 {
		t.Fatalf("hits first=%d second=%d, want 1/2", firstHits.Load(), secondHits.Load())
	}
}

func TestBSVBroadcasterStatusMapsFieldsAndRejectedException(t *testing.T) {
	responses := []bsvTransactionStatus{
		{TxID: strings.ToUpper(fixedStatusTxID), TxStatus: "IMMUTABLE", BlockHash: "block", BlockHeight: 900001, MerklePath: "beef"},
		{TxID: strings.ToUpper(fixedStatusTxID), TxStatus: "REJECTED", ExtraInfo: "no network verdict from nodes"},
	}
	var call atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		index := int(call.Add(1)) - 1
		_ = json.NewEncoder(w).Encode(responses[index])
	}))
	t.Cleanup(server.Close)
	client := bsvClient(BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: server.URL})
	mined, err := client.QueryStatus(fixedStatusTxID)
	if err != nil || mined.TxID != fixedStatusTxID || mined.Status != "MINED" || mined.BlockHash != "block" || mined.BlockHeight != 900001 || mined.MerklePath != "beef" {
		t.Fatalf("mined status = %+v, %v", mined, err)
	}
	unknown, err := client.QueryStatus(fixedStatusTxID)
	if err != nil || unknown.Status != "UNKNOWN" {
		t.Fatalf("rejected exception = %+v, %v", unknown, err)
	}
}

func TestQueryStatus404MovesToNextLifecycleEndpoint(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	t.Cleanup(first.Close)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ARCResponse{TxID: fixedStatusTxID, Status: "MINED"})
	}))
	t.Cleanup(second.Close)
	response, err := bsvClient(
		BroadcasterEndpoint{Kind: BroadcasterBSVBroadcaster, URL: first.URL},
		BroadcasterEndpoint{Kind: BroadcasterARC, URL: second.URL},
	).QueryStatus(fixedStatusTxID)
	if err != nil || response.Status != "MINED" {
		t.Fatalf("QueryStatus = %+v, %v", response, err)
	}
}
