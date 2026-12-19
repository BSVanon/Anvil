package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func serveSidecarPaymentTest(srv *Server, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	return w
}

func TestSidecarFixedAdmissionRefusesBeforeCharging(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
		status           int
	}{
		{"slot held", "", "ERR_SIDECAR_BUSY", http.StatusServiceUnavailable},
		{"unhealthy", "", "ERR_SIDECAR_UNAVAILABLE", http.StatusServiceUnavailable},
		{"declared oversize", "12345", "ERR_SIDECAR_BODY_TOO_LARGE", http.StatusRequestEntityTooLarge},
		{"no gate", "", codeSidecarPaymentUnavailable, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fix := newBRC121Fix(t, 7)
			stub := newSidecarStub(t, nil)
			configure := func(e *sidecar.Entry) {
				e.Auth, e.PriceSats, e.MaxConcurrent, e.MaxBodyBytes = "none", 7, 1, 4
			}
			var registry *sidecar.Registry
			if tc.name == "unhealthy" {
				registry = sidecar.New(t.TempDir(), nil)
				entry := sidecar.DefaultEntry("x", stub.server.URL)
				configure(&entry)
				require.NoError(t, registry.Add(entry))
			} else {
				registry, _ = runSidecarRegistry(t, stub.server.URL, configure)
			}
			srv := testServer(t)
			if tc.name != "no gate" {
				srv.paymentGate = fix.pg
			}
			srv.SetSidecars(registry)
			const path = "/svc/x/a"
			if tc.name == "slot held" {
				entry, ok := registry.Get("x")
				require.True(t, ok)
				slot, failure := registry.Reserve(httptest.NewRequest(http.MethodPost, path, nil), entry)
				require.Nil(t, failure)
				defer slot.Release()
			}

			w := serveSidecarPaymentTest(srv, path, tc.body, fix.payment(t, 7, brc121Pay{}))
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), tc.code)
			require.Empty(t, w.Header().Get("Retry-After"))
			require.Empty(t, w.Header().Get(HeaderX402Receipt))
			internalized, _ := fix.wallet.recorded()
			require.Zero(t, internalized)
			require.Empty(t, stub.recorded())
		})
	}
}

func TestSidecarDynamicAdmissionRequiresPaymentCapabilityBeforeProbe(t *testing.T) {
	for _, cause := range []string{"no gate", "no BRC-105", "no payee", "slot held"} {
		t.Run(cause, func(t *testing.T) {
			f := newPaidSidecarFixture(t, func(e *sidecar.Entry) {
				dynamicPricing(100)(e)
				e.MaxConcurrent = 1
			}, quoting("50"))
			const path = "/svc/x/a"
			pg := f.srv.paymentGate
			code := codeSidecarPaymentUnavailable
			switch cause {
			case "no gate":
				f.srv.paymentGate = nil
				defer func() { f.srv.paymentGate = pg }()
			case "no BRC-105":
				b := pg.brc105
				pg.brc105 = nil
				defer func() { pg.brc105 = b }()
			case "no payee":
				pg.payeeScriptHex = ""
			case "slot held":
				code = "ERR_SIDECAR_BUSY"
				entry, ok := f.srv.sidecars.Get("x")
				require.True(t, ok)
				slot, failure := f.srv.sidecars.Reserve(httptest.NewRequest(http.MethodGet, path, nil), entry)
				require.Nil(t, failure)
				defer slot.Release()
			}
			status, body, capture, err := f.fetch(t, payingClient(t, brc105BuiltValid), http.MethodGet, path, nil, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusServiceUnavailable, status)
			require.Contains(t, body, code)
			require.Nil(t, capture.offer)
			require.Empty(t, f.stub.recorded())
			require.Empty(t, f.wallet.internalized())
		})
	}
}

func TestSidecarFixedPriceDoesNotOfferOrDebitChannel(t *testing.T) {
	f := newChannelPaidFixture(t)
	f.srv.paymentGate.arcClient = usePaymentTransport(t, nil)
	stub := newSidecarStub(t, nil)
	registry, _ := runSidecarRegistry(t, stub.server.URL, func(e *sidecar.Entry) { e.Auth, e.PriceSats = "none", 5 })
	f.srv.SetSidecars(registry)
	const path = "/svc/x/a"
	for _, headers := range []map[string]string{nil, {
		headerChannelID: f.channelID, headerChannelSeq: "1", headerChannelAmount: "5", headerChannelSig: f.signature(5),
	}} {
		w := serveSidecarPaymentTest(f.srv, path, "", headers)
		require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
		require.Empty(t, w.Header().Get(headerChannelAccept))
		require.Empty(t, w.Header().Get(headerChannelTerms))
	}
	require.Empty(t, stub.recorded())
	// The same signed update is still usable on an ordinary priced route.
	require.Equal(t, http.StatusOK, f.update(1, 5, nil).Code)
}

func TestSidecarFixedPriceUpstream402DoesNotBecomeAChallenge(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats = 7 }, func(w http.ResponseWriter, _ sidecarCall) {
		w.Header().Set(sidecar.HeaderPrice, "50")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, sidecarSecret402)
	})
	status, body, capture, err := f.fetch(t, f.operator, http.MethodGet, "/svc/x/a", nil, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadGateway, status)
	require.Contains(t, body, `"code":"ERR_SIDECAR_UNAVAILABLE"`)
	require.NotContains(t, body, sidecarSecret402)
	require.Nil(t, capture.offer)
	require.Len(t, f.stub.recorded(), 1)
	require.Empty(t, f.wallet.internalized())
}

func TestSidecarFixedDirectOverpaymentSignsActualAmount(t *testing.T) {
	var submitted atomic.Int32
	arc := usePaymentTransport(t, func(r *http.Request) (*http.Response, error) {
		submitted.Add(1)
		return arcJSONResponse(t, r, "SEEN_ON_NETWORK"), nil
	})
	srv := testServer(t)
	srv.paymentGate = NewPaymentGate(PaymentGateConfig{PriceSats: 7, PayeeScriptHex: testPayeeScript(t), ARCClient: arc})
	t.Cleanup(srv.paymentGate.close)
	stub := newSidecarStub(t, nil)
	registry, secrets := runSidecarRegistry(t, stub.server.URL, func(e *sidecar.Entry) { e.Auth, e.PriceSats = "none", 7 })
	srv.SetSidecars(registry)
	const path = "/svc/x/a"
	offer := decodeDirectOffer(t, serveSidecarPaymentTest(srv, path, "", nil))
	require.Equal(t, 7, offer.AmountSats)
	require.Contains(t, offer.Accepts, HeaderBSVPayment)
	tx := buildSignedDirectPaymentTx(t, offer.PayeeLockingScriptHex, 8)
	ef, err := tx.EFHex()
	require.NoError(t, err)
	w := serveSidecarPaymentTest(srv, path, "", map[string]string{HeaderBSVPayment: ef})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.EqualValues(t, 1, submitted.Load())
	require.NotEmpty(t, w.Header().Get(HeaderX402Receipt))
	calls := stub.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, sidecar.Caller{IdentityKey: "unknown", SatoshisPaid: 8, Accepted: true, Txid: tx.TxID().String()},
		verifiedCaller(t, secrets, calls[0]))
}
