package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
)

func defaultTotal(name string) uint64 {
	return counters.Default.Operator().Families[name].Total
}

func postBroadcast(t *testing.T, srv *Server, query string, body []byte) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/broadcast"+query, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/octet-stream")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w.Code
}

// Broadcasts count when the broadcaster walk accepted the transaction and
// nothing rejected it; a rejection (ARC REJECTED) and a bad body count nothing.
func TestBroadcastsCountOnlyWhatWasAccepted(t *testing.T) {
	seen := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"txStatus":"SEEN_ON_NETWORK","txid":"abc"}`))
	}))
	t.Cleanup(seen.Close)
	rejected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(465)
		_, _ = w.Write([]byte(`{"title":"fee too low"}`))
	}))
	t.Cleanup(rejected.Close)
	beef := buildValidBEEF(t)

	before := defaultTotal(counters.BroadcastsAccepted)
	if code := postBroadcast(t, testServerWithARC(t, seen.URL), "?arc=true", beef); code != http.StatusOK {
		t.Fatalf("accepted broadcast = %d", code)
	}
	if got := defaultTotal(counters.BroadcastsAccepted); got != before+1 {
		t.Fatalf("accepted broadcast counted %d, want 1", got-before)
	}

	before = defaultTotal(counters.BroadcastsAccepted)
	if code := postBroadcast(t, testServerWithARC(t, rejected.URL), "?arc=true", beef); code != http.StatusOK {
		t.Fatalf("rejected broadcast = %d", code)
	}
	if got := defaultTotal(counters.BroadcastsAccepted); got != before {
		t.Fatalf("an ARC-rejected broadcast counted %d", got-before)
	}

	if code := postBroadcast(t, testServerWithARC(t, seen.URL), "", []byte("not a beef")); code == http.StatusOK {
		t.Fatalf("garbage body = %d", code)
	}
	if got := defaultTotal(counters.BroadcastsAccepted); got != before {
		t.Fatalf("a refused body counted %d", got-before)
	}
}
