package v3engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// countingTracker is a SLAP tracker that answers every lookup with an empty
// output list and counts the requests it receives.
type countingTracker struct {
	URL  string
	hits atomic.Int64
}

func newCountingTracker(t *testing.T) *countingTracker {
	t.Helper()
	ct := &countingTracker{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct.hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"output-list","outputs":[]}`)
	}))
	t.Cleanup(srv.Close)
	ct.URL = srv.URL
	return ct
}
