package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func okSidecar(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "served") }

// An auth=none entry counts each client address: the limit is per address,
// the refusal is the fixed 429 code with Retry-After, and the address is not
// echoed back.
func TestSidecarClientLimitAuthNoneKeysByAddress(t *testing.T) {
	handler, _, _, forwards := sidecarFixture(t, okSidecar, func(e *sidecar.Entry) { e.ClientRatePerMin, e.ClientBurst = 60, 2 })
	get := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/svc/x/a", nil)
		req.RemoteAddr = remote
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	for range 2 {
		require.Equal(t, http.StatusOK, get("198.51.100.7:4000").Code)
	}
	over := get("198.51.100.7:4001") // another port, same client
	require.Equal(t, http.StatusTooManyRequests, over.Code)
	require.Contains(t, over.Body.String(), `"code":"ERR_SIDECAR_CLIENT_RATE"`)
	require.Equal(t, "1", over.Header().Get("Retry-After"))
	require.NotContains(t, over.Body.String(), "198.51.100.7")
	require.Equal(t, http.StatusOK, get("198.51.100.8:4000").Code, "another address has its own bucket")
	require.EqualValues(t, 3, forwards.Load(), "the refused request was not forwarded")
}

// A BRC-31 entry counts each verified identity, not the address.
func TestSidecarClientLimitBRC31KeysByIdentity(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.ClientRatePerMin, e.ClientBurst = 60, 2 }, nil)
	_, _, alice := newKeyWallet(t)
	_, _, bob := newKeyWallet(t)
	for range 2 {
		status, _, _, err := f.fetch(t, alice, http.MethodGet, "/svc/x/a", nil, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
	}
	status, body, _, err := f.fetch(t, alice, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err, "the refusal is signed like any other answer")
	require.Equal(t, http.StatusTooManyRequests, status)
	require.Contains(t, body, `"code":"ERR_SIDECAR_CLIENT_RATE"`)
	status, _, _, err = f.fetch(t, bob, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, "another identity has its own bucket")
	require.Len(t, f.stub.recorded(), 3)
}

// With no client_rate_per_min nothing is limited, as before.
func TestSidecarClientLimitOffByDefault(t *testing.T) {
	handler, _, _, forwards := sidecarFixture(t, okSidecar, nil)
	for range 150 {
		req := httptest.NewRequest(http.MethodGet, "/svc/x/a", nil)
		req.RemoteAddr = "198.51.100.7:4000"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}
	require.EqualValues(t, 150, forwards.Load())
}

// The operator, by admin identity or token, is not counted against a limited
// entry; a stranger on the same entry still is.
func TestSidecarClientLimitSkipsTheOperator(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.ClientRatePerMin, e.ClientBurst = 60, 1 }, nil)
	for range 4 {
		status, _, _, err := f.fetch(t, f.operator, http.MethodGet, "/svc/x/a", nil, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status, "operator identity")
	}
	f.srv.authToken = "token"
	for range 4 {
		req := httptest.NewRequest(http.MethodGet, "https://storage.invalid/svc/x/b", nil)
		req.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "operator token")
	}
	_, _, stranger := newKeyWallet(t)
	status, _, _, err := f.fetch(t, stranger, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	status, _, _, err = f.fetch(t, stranger, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, status)
}
