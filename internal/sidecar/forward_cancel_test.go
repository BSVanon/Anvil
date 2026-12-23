package sidecar

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func slotRequest(ctx context.Context) *http.Request {
	return httptest.NewRequestWithContext(ctx, http.MethodGet, "/svc/x", nil)
}

// A client that cancels mid-forward frees the entry's one slot the moment the
// forward ends, without waiting for the caller (the handler, perhaps still
// settling a payment) to call Release.
func TestClientCancelMidForwardFreesSlotAtOnce(t *testing.T) {
	reached := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		reached <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(upstream.Close)
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("x", upstream.URL)
	entry.MaxConcurrent = 1
	require.NoError(t, r.Add(entry))
	r.probe(t.Context(), r.services["x"])
	entry, _ = r.Get("x")

	ctx, cancel := context.WithCancel(t.Context())
	res, failure := r.Reserve(slotRequest(ctx), entry)
	require.Nil(t, failure)
	done := make(chan *Failure, 1)
	go func() { done <- res.Forward(httptest.NewRecorder(), slotRequest(ctx), Caller{IdentityKey: "unknown"}) }()
	select {
	case <-reached:
	case <-time.After(3 * time.Second):
		t.Fatal("forward never reached the upstream")
	}
	_, busy := r.Reserve(slotRequest(t.Context()), entry)
	require.NotNil(t, busy, "the slot is held while the client waits")
	require.Equal(t, "ERR_SIDECAR_BUSY", busy.Code)

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled forward did not return")
	}
	// res.Release is deliberately not called yet.
	again, failure := r.Reserve(slotRequest(t.Context()), entry)
	require.Nil(t, failure, "the cancelled client's slot is free at once")
	again.Release()
	res.Release() // a later Release by the caller is harmless
	res.Release()
	r.mu.RLock()
	defer r.mu.RUnlock()
	require.Empty(t, r.inFlight, "no slot is leaked or released twice")
}

// A forward that finishes normally keeps its slot until the caller releases it.
func TestFinishedForwardKeepsSlotUntilRelease(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(upstream.Close)
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("x", upstream.URL)
	entry.MaxConcurrent = 1
	require.NoError(t, r.Add(entry))
	r.probe(t.Context(), r.services["x"])
	entry, _ = r.Get("x")
	res, failure := r.Reserve(slotRequest(t.Context()), entry)
	require.Nil(t, failure)
	require.Nil(t, res.Forward(httptest.NewRecorder(), slotRequest(t.Context()), Caller{IdentityKey: "unknown"}))
	_, busy := r.Reserve(slotRequest(t.Context()), entry)
	require.NotNil(t, busy)
	res.Release()
	again, failure := r.Reserve(slotRequest(t.Context()), entry)
	require.Nil(t, failure)
	again.Release()
}

// An upstream 205 reaches the client with no body and a zero length, whatever
// the side-car sent; 200 and 204 are unchanged.
func TestUpstream205BodyIsStripped(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
		length string
	}{
		{http.StatusResetContent, "must not arrive", "", "0"},
		{http.StatusOK, "kept", "kept", "4"},
		{http.StatusNoContent, "dropped by net/http", "", ""},
	} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		r := New(t.TempDir(), nil)
		entry := DefaultEntry("x", upstream.URL)
		require.NoError(t, r.Add(entry))
		r.probe(t.Context(), r.services["x"])
		entry, _ = r.Get("x")
		rec := httptest.NewRecorder()
		require.Nil(t, r.Forward(rec, slotRequest(t.Context()), entry, Caller{IdentityKey: "unknown"}))
		require.Equal(t, tc.status, rec.Code)
		require.Equal(t, tc.want, rec.Body.String(), "status %d", tc.status)
		require.Equal(t, tc.length, rec.Header().Get("Content-Length"), "status %d", tc.status)
		upstream.Close()
	}
}
