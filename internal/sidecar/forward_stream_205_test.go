package sidecar

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// A stream entry's 205 takes the buffered path and goes out with no body and a
// zero length. Without that branch the stream copy would write the worker's
// body; a 200 on the same entry still streams.
func TestStreamEntry205BodyIsStripped(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{{http.StatusResetContent, "must not arrive", ""}, {http.StatusOK, "streamed", "streamed"}} {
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
		entry.Auth, entry.Stream = "none", StreamResponse
		require.NoError(t, r.Add(entry))
		r.probe(t.Context(), r.services["x"])
		entry, _ = r.Get("x")
		rec := httptest.NewRecorder()
		require.Nil(t, r.Forward(rec, slotRequest(t.Context()), entry, Caller{IdentityKey: "unknown"}))
		require.Equal(t, tc.status, rec.Code)
		require.Equal(t, tc.want, rec.Body.String(), "status %d", tc.status)
		if tc.status == http.StatusResetContent {
			require.Equal(t, "0", rec.Header().Get("Content-Length"))
		}
		upstream.Close()
	}
}
