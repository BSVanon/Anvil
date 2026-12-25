package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

// An auth=brc31 side-car refuses a request without BRC-31 (401
// ERR_BRC31_REQUIRED) and forwards nothing; with BRC-31 the node forwards
// the verified identity exactly and AuthFetch verifies the node's signed
// answer (Fetch fails on an unsigned or mis-signed response).
func TestSidecarBRC31RequiresAuthAndForwardsVerifiedIdentity(t *testing.T) {
	f := newPaidSidecarFixture(t, nil, nil)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://storage.invalid/svc/x/a", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Contains(t, w.Body.String(), `"code":"ERR_BRC31_REQUIRED"`)
	require.Empty(t, f.stub.recorded())

	_, clientHex, client := newKeyWallet(t)
	status, body, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a?q=1", nil, nil)
	require.NoError(t, err, "AuthFetch verifies the node's signed response")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "served", body)
	require.Nil(t, capture.offer)
	calls := f.stub.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, "/a", calls[0].path)
	require.Equal(t, "q=1", calls[0].query)
	require.Equal(t, sidecar.Caller{IdentityKey: clientHex}, verifiedCaller(t, f.secrets, calls[0]))
}

// A BRC-31 side-car request is capped at its entry's max_body_bytes before
// anything reads it: a declared body over that cap (and under the table's
// 64 KiB fallback) is refused unread.
func TestSidecarBRC31BodyCapIsTheEntrys(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.MaxBodyBytes = 1000 }, nil)
	reader := &brc31CountingReader{remaining: 5000}
	req := httptest.NewRequest(http.MethodPost, "https://storage.invalid/svc/x/a", reader)
	req.ContentLength = 5000
	setUnsignedBRC31Headers(req)
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	// At most the one byte of the server's unread-body probe
	// (serveAndAbandonUnread), as for every refused BRC-31 request.
	require.LessOrEqual(t, reader.read.Load(), int64(1))
	require.Empty(t, f.stub.recorded())
}

// An unknown side-car name keeps the main mux's 404, byte for byte, for a
// request carrying BRC-31 headers too.
func TestSidecarBRC31UnknownNameParity(t *testing.T) {
	f := newPaidSidecarFixture(t, nil, nil)
	serve := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://storage.invalid"+path, strings.NewReader("{}"))
		setUnsignedBRC31Headers(req)
		w := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(w, req)
		return w
	}
	want := serve("/no-such-route")
	for _, path := range []string{"/svc/unknown", "/svc/unknown/a", "/svc/"} {
		got := serve(path)
		require.Equal(t, http.StatusNotFound, want.Code)
		require.Equal(t, want.Code, got.Code, path)
		require.Equal(t, want.Body.String(), got.Body.String(), path)
		require.True(t, reflect.DeepEqual(want.Result().Header, got.Result().Header), path)
	}
	require.Empty(t, f.stub.recorded())
}

func TestSidecarBRC31SignsMethodAndPathRefusals(t *testing.T) {
	f := newPaidSidecarFixture(t, nil, nil)
	_, _, client := newKeyWallet(t)
	status, body, _, err := f.fetch(t, client, http.MethodDelete, "/svc/x/a", nil, nil)
	require.NoError(t, err, "AuthFetch verifies the signed 405")
	require.Equal(t, http.StatusMethodNotAllowed, status)
	require.Contains(t, body, `"code":"ERR_SIDECAR_METHOD_NOT_ALLOWED"`)
	for _, path := range []string{"/svc/x/../a", "/svc/x//a", "/svc/x/%2e%2e/a"} {
		status, body, _, err := f.fetch(t, client, http.MethodPost, path, nil, []byte("test"))
		require.NoError(t, err, "AuthFetch verifies the signed 400 for %s", path)
		require.Equal(t, http.StatusBadRequest, status, path)
		require.Contains(t, body, `"code":"ERR_SIDECAR_BAD_PATH"`, path)
	}
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/svc/x/a%2fb", nil))
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), `"code":"ERR_SIDECAR_BAD_PATH"`)
	require.Empty(t, f.stub.recorded())
}

// With no payment, a fixed-priced BRC-31 side-car answers the gate's 402 in
// the same shape as POST /upload at the same price: the same status, header
// names, BRC-105 version and price, and body fields, code and amount.
func TestSidecarFixedPriceChallengeHasUploadShape(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 410 }, nil)
	f.srv.paymentGate.arcClient = usePaymentTransport(t, nil)
	require.EqualValues(t, 410, quotedPrice(t, f.storageUploadFixture, 4096, 43200))
	_, _, base := newKeyWallet(t)
	client := unpayingClient{base}
	body := []byte(`{"fileSize":4096,"retentionPeriod":43200}`)
	headers := map[string]string{"Content-Type": "application/json"}
	_, _, upload, err := f.fetch(t, client, http.MethodPost, "/upload", headers, body)
	require.Error(t, err)
	_, _, svc, err := f.fetch(t, client, http.MethodPost, "/svc/x/a", headers, body)
	require.Error(t, err)
	require.NotNil(t, upload.offer)
	require.NotNil(t, svc.offer)
	require.Empty(t, f.stub.recorded(), "an unpaid fixed-price request is not forwarded")

	names := func(h http.Header) []string {
		out := make([]string, 0, len(h))
		for name := range h {
			out = append(out, name)
		}
		sort.Strings(out)
		return out
	}
	require.Equal(t, upload.offer.StatusCode, svc.offer.StatusCode)
	// Since slice 7 step 2 a side-car offer names the multipart transport
	// as /upload's does.
	require.Equal(t, "header, multipart", upload.offer.Header.Get(headerBRC105Transports))
	require.Equal(t, "header, multipart", svc.offer.Header.Get(headerBRC105Transports))
	require.Equal(t, corsPaidExposedHeaders+", "+headerBRC105Transports, upload.offer.Header.Get("Access-Control-Expose-Headers"))
	require.Equal(t, corsPaidExposedHeaders+", "+headerBRC105Transports, svc.offer.Header.Get("Access-Control-Expose-Headers"))
	require.Equal(t, names(upload.offer.Header), names(svc.offer.Header))
	for _, name := range []string{headerBRC105Version, headerBRC105Sats} {
		require.Equal(t, upload.offer.Header.Get(name), svc.offer.Header.Get(name), name)
	}
	require.Equal(t, "410", svc.offer.Header.Get(headerBRC105Sats))
	require.NotEmpty(t, svc.offer.Header.Get(headerBRC105Prefix))
	var uploadBody, svcBody map[string]any
	require.NoError(t, json.Unmarshal(upload.offerBytes, &uploadBody))
	require.NoError(t, json.Unmarshal(svc.offerBytes, &svcBody))
	keys := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for key := range m {
			out = append(out, key)
		}
		sort.Strings(out)
		return out
	}
	require.Equal(t, keys(uploadBody), keys(svcBody))
	for _, key := range []string{"amount_sats", "code", "accepts"} {
		require.Equal(t, uploadBody[key], svcBody[key], key)
	}
}

// A paid request is forwarded once with the price charged, Accepted and the
// payment's txid; the node wallet holds the payment. Presenting the same
// payment again is refused and forwards nothing.
func TestSidecarFixedPricePaidForwardsReceiptAndRefusesReplay(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 410 }, nil)
	client := payingClient(t, brc105BuiltValid)
	status, body, capture, err := f.fetch(t, client, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "served", body)
	require.Equal(t, "410", capture.offer.Header.Get(headerBRC105Sats))
	calls := f.stub.recorded()
	require.Len(t, calls, 1)
	txid := paymentTxid(t, capture.payment())
	require.Equal(t, sidecar.Caller{IdentityKey: identityHex(t, client), SatoshisPaid: 410, Accepted: true, Txid: txid},
		verifiedCaller(t, f.secrets, calls[0]))
	require.Equal(t, []uint64{410}, f.wallet.internalized())

	status, _, _, err = f.fetch(t, client, http.MethodGet, "/svc/x/a", map[string]string{HeaderBSVPayment: capture.payment()}, nil)
	require.NoError(t, err)
	require.NotEqual(t, http.StatusOK, status)
	require.GreaterOrEqual(t, status, 400)
	require.Len(t, f.stub.recorded(), 1, "a replayed payment forwards nothing")
	require.Equal(t, []uint64{410}, f.wallet.internalized())
}

// A BRC-105 payment one satoshi short is refused by the gate as on every
// BRC-105 route (400 ERR_PAYMENT_FAILED, BRC-105 section 7.1), before any
// wallet action, and nothing is forwarded.
func TestSidecarFixedPriceUnderpaymentRefused(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 410 }, nil)
	status, body, _, err := f.fetch(t, payingClient(t, brc105BuiltUnderpaid), http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, body, `"code":"ERR_PAYMENT_FAILED"`)
	require.Empty(t, f.stub.recorded())
	require.Empty(t, f.wallet.internalized())
}

// The operator is served free on a priced side-car: over BRC-31 with its own
// identity forwarded, and with the operator token alone with the node's
// identity forwarded. Neither sees a challenge or pays.
func TestSidecarOperatorServedFree(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 410 }, nil)
	status, body, capture, err := f.fetch(t, f.operator, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "served", body)
	require.Nil(t, capture.offer)
	require.Empty(t, capture.payment())

	f.srv.authToken = "token"
	req := httptest.NewRequest(http.MethodGet, "https://storage.invalid/svc/x/b", nil)
	req.Header.Set("Authorization", "Bearer token")
	w := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	calls := f.stub.recorded()
	require.Len(t, calls, 2)
	require.Equal(t, sidecar.Caller{IdentityKey: f.opHex}, verifiedCaller(t, f.secrets, calls[0]))
	require.Equal(t, sidecar.Caller{IdentityKey: f.nodeHex}, verifiedCaller(t, f.secrets, calls[1]))
	require.Empty(t, f.wallet.internalized())
}
