package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestSidecarChunkedBodyIsBoundBeforeOfferAndPayment(t *testing.T) {
	fix, srv, stub, _ := newPublicPaymentSidecar(t, func(e *sidecar.Entry) { e.MaxBodyBytes = 4 })
	post := func(body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/svc/x/a", io.NopCloser(strings.NewReader(body)))
		require.Negative(t, req.ContentLength)
		req.TransferEncoding = []string{"chunked"}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	payment := fix.payment(t, 7, brc121Pay{})
	for _, headers := range []map[string]string{nil, payment} {
		w := post("12345", headers)
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		requireNoSidecarOffer(t, w)
		require.Empty(t, w.Header().Get(HeaderX402Receipt))
	}
	recorded, _ := fix.wallet.recorded()
	require.Zero(t, recorded)
	require.Empty(t, stub.recorded())

	w := post("1234", payment)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	calls := stub.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, []byte("1234"), calls[0].body)
}

func TestSidecarWithoutUsableMethodIsUnavailableAndUnlisted(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.Auth, e.PriceSats = "none", 7 }, nil)
	require.Nil(t, f.srv.paymentGate.arcClient)
	require.Nil(t, f.srv.paymentGate.brc121)
	w := serveSidecarPaymentTest(f.srv, "/svc/x/a", "", nil)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Contains(t, w.Body.String(), codeSidecarPaymentUnavailable)
	requireNoSidecarOffer(t, w)
	require.Empty(t, listedSidecars(t, f.srv))
	require.Empty(t, f.stub.recorded())
}

func TestSidecarFixedBRC105OfferOmitsDirectWithoutARC(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 7 }, nil)
	require.Nil(t, f.srv.paymentGate.arcClient)
	status, _, capture, err := f.fetch(t, payingClient(t, brc105BuiltValid), http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.NotNil(t, capture.offer)
	require.NotEmpty(t, capture.offer.Header.Get(headerBRC105Prefix))
	require.NotContains(t, string(capture.offerBytes), "accepts")
	require.NotContains(t, string(capture.offerBytes), "payee_locking_script_hex")
}

func TestSidecarBRC121JournalAtCapacityMakesNoOffer(t *testing.T) {
	fix, srv, stub, _ := newPublicPaymentSidecar(t, nil)
	fillSidecarBRC121Journal(fix.pg.brc121.journal)
	w := serveSidecarPaymentTest(srv, "/svc/x/a", "", nil)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Contains(t, w.Body.String(), codeSidecarPaymentUnavailable)
	requireNoSidecarOffer(t, w)
	require.Empty(t, stub.recorded())
}

func TestSidecarDirectRecoveryAtCapacitySuppressesFreshOffers(t *testing.T) {
	fix, srv, stub, _ := newPublicPaymentSidecar(t, nil)
	pg := fix.pg
	pg.headersFresh = func(time.Time) bool { return false }
	pg.recoveries.capacity = 1
	now := time.Now()
	pg.recoveries.now = func() time.Time { return now }
	pg.arcClient = usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "STORED"), nil
	})

	const path = "/svc/x/a"
	require.NotEmpty(t, listedSidecars(t, srv))
	offer := decodeDirectOffer(t, serveSidecarPaymentTest(srv, path, "", nil))
	tx := buildSignedDirectPaymentTx(t, offer.PayeeLockingScriptHex, 7)
	ef, err := tx.EFHex()
	require.NoError(t, err)
	payment := map[string]string{HeaderBSVPayment: ef}
	w := serveSidecarPaymentTest(srv, path, "", payment)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, codePaymentSubmitUncertain, codeOf(t, w))

	require.Empty(t, listedSidecars(t, srv))
	w = serveSidecarPaymentTest(srv, path, "", nil)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Equal(t, codeSidecarPaymentUnavailable, codeOf(t, w))
	requireNoSidecarOffer(t, w)
	require.Empty(t, stub.recorded())

	pg.headersFresh = nil
	require.NotEmpty(t, listedSidecars(t, srv))
	w = serveSidecarPaymentTest(srv, path, "", nil)
	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	require.Equal(t, "7", w.Header().Get(headerBRC121Sats))
	require.NotContains(t, w.Body.String(), "payee_locking_script_hex")

	pg.headersFresh = func(time.Time) bool { return false }
	pg.arcClient = usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	w = serveSidecarPaymentTest(srv, path, "", payment)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotEmpty(t, w.Header().Get(HeaderX402Receipt))
	require.Len(t, stub.recorded(), 1)

	_, _, mismatch, full := pg.recoveries.begin(*tx.TxID(), "expired", nil)
	require.False(t, mismatch)
	require.False(t, full)
	require.Empty(t, listedSidecars(t, srv))
	now = now.Add(pg.recoveries.window)
	require.NotEmpty(t, listedSidecars(t, srv))
	decodeDirectOffer(t, serveSidecarPaymentTest(srv, path, "", nil))
}

func TestSidecarFullPrefixJournalStopsIssuanceButAllowsSettlement(t *testing.T) {
	f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
	client := payingClient(t, brc105BuiltValid)
	const path = "/svc/x/a"
	require.Len(t, listedSidecars(t, f.srv), 2)
	payment := captureUnsubmittedSidecarPayment(t, f, client, http.MethodGet, path, nil, nil)
	require.Len(t, f.stub.recorded(), 1)

	store := f.srv.paymentGate.brc105.prefixes
	store.mu.Lock()
	expires := store.now().Add(brc105PrefixTTL)
	for i := len(store.entries); i < brc105PrefixCapacity; i++ {
		store.entries[fmt.Sprintf("prefix-%d", i)] = brc105PrefixEntry{expires: expires, identity: "other"}
	}
	store.mu.Unlock()

	require.Empty(t, listedSidecars(t, f.srv))
	status, body, capture, err := f.fetch(t, client, http.MethodGet, path, nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, status, body)
	require.Contains(t, body, codeSidecarPaymentUnavailable)
	require.Nil(t, capture.offer)
	require.Len(t, f.stub.recorded(), 1)
	require.Empty(t, f.wallet.internalized())

	status, body, _, err = f.fetch(t, client, http.MethodGet, path, map[string]string{HeaderBSVPayment: payment}, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status, body)
	require.Len(t, f.stub.recorded(), 2)
	require.Equal(t, []uint64{50}, f.wallet.internalized())
}

func TestSidecarBRC105SettlementUnavailableStopsBeforeProbe(t *testing.T) {
	for _, cause := range []string{"full recovery store", "replay storage unavailable"} {
		t.Run(cause, func(t *testing.T) {
			f := newPaidSidecarFixture(t, dynamicPricing(100), quoting("50"))
			pg := f.srv.paymentGate
			if cause == "full recovery store" {
				store := pg.brc105.recovery
				store.mu.Lock()
				store.count = brc105RecoveryCapacity
				store.mu.Unlock()
			} else {
				pg.setPaymentReplayState(paymentReplayUnavailable)
			}
			status, body, capture, err := f.fetch(t, payingClient(t, brc105BuiltValid), http.MethodGet, "/svc/x/a", nil, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, status)
			require.Contains(t, body, codeSidecarPaymentUnavailable)
			require.Nil(t, capture.offer)
			require.Empty(t, f.stub.recorded())
			require.Empty(t, f.wallet.internalized())
		})
	}
}

func newPublicPaymentSidecar(t *testing.T, configure func(*sidecar.Entry)) (*brc121Fix, *Server, *sidecarStub, *sidecar.Secrets) {
	t.Helper()
	fix := newBRC121Fix(t, 7)
	stub := newSidecarStub(t, nil)
	registry, secrets := runSidecarRegistry(t, stub.server.URL, func(e *sidecar.Entry) {
		e.Auth, e.PriceSats = "none", 7
		if configure != nil {
			configure(e)
		}
	})
	srv := testServer(t)
	srv.paymentGate = fix.pg
	srv.SetSidecars(registry)
	return fix, srv, stub, secrets
}

func fillSidecarBRC121Journal(journal *brc121Journal) {
	journal.mu.Lock()
	defer journal.mu.Unlock()
	for i := len(journal.kept); i < maxBRC121JournalEntries; i++ {
		journal.kept[fmt.Sprintf("test-%d", i)] = 0
	}
}

func requireNoSidecarOffer(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for _, header := range []string{headerBRC105Prefix, headerBRC105Sats, headerBRC121Sats, headerBRC121Server} {
		require.Empty(t, w.Header().Get(header), header)
	}
	require.NotContains(t, w.Body.String(), "payee_locking_script_hex")
}
