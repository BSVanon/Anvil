package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func assertGatewayDiscovery(t *testing.T, srv *Server, x402, paths doctor.Status) {
	t.Helper()
	inputs := srv.adminDoctorInputs()
	inputs.Configured = true
	results := doctor.Collect(t.Context(), inputs).Results
	assertDoctorStatus(t, results, "x402.discovery", x402)
	assertDoctorStatus(t, results, "payment_paths.discovery", paths)
}

// Simulate an incomplete discovery document without altering the mounted routes.
func hideDoctorDiscoveryEndpoints(t *testing.T, paths ...string) {
	t.Helper()
	paidEndpointsMu.Lock()
	defer paidEndpointsMu.Unlock()
	original := paidEndpoints
	paidEndpoints = slices.DeleteFunc(slices.Clone(original), func(entry PaidEndpoint) bool {
		return slices.Contains(paths, entry.Path)
	})
	t.Cleanup(func() {
		paidEndpointsMu.Lock()
		defer paidEndpointsMu.Unlock()
		paidEndpoints = original
	})
}

func TestGatewayDoctorTopicOnlyDiscoveryCoverage(t *testing.T) {
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		*cfg = withEarnings(t, *cfg)
		cfg.PayeeScriptHex = testPayeeScript(t)
		cfg.EndpointPrices = map[string]int{"/relay/q": 10}
		cfg.AllowPassthrough = true
	})
	srv.SetRelay(relay.New(relay.Options{PriceSats: 10}))
	seedEnvelope(t, srv.envelopeStore, "probe:priced", passthrough(testPayeeScript(t), 1))
	require.Zero(t, srv.paymentGate.priceSats)
	for _, path := range []string{"/data", "/data/subscribe"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+"?topic=probe:priced", nil))
		require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), `"amount_sats":1`)
		entry := discoveryEndpoints(t, srv)["GET "+path]
		require.Zero(t, entry.Price)
		require.True(t, entry.Varies)
	}
	t.Run("listed as varying", func(t *testing.T) {
		assertGatewayDiscovery(t, srv, doctor.StatusOK, doctor.StatusOK)
	})
	t.Run("topic route missing", func(t *testing.T) {
		hideDoctorDiscoveryEndpoints(t, "/data")
		assertGatewayDiscovery(t, srv, doctor.StatusFail, doctor.StatusWarn)
	})
}

func TestGatewayDoctorBEEFDiscoveryCoverage(t *testing.T) {
	path := "/tx/" + strings.Repeat("0", 64) + "/beef"
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		*cfg = withEarnings(t, *cfg)
		cfg.PayeeScriptHex = testPayeeScript(t)
		cfg.EndpointPrices = map[string]int{"/stats": 5, path: 7}
	})
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	require.Equal(t, http.StatusPaymentRequired, recorder.Code, recorder.Body.String())
	require.Contains(t, recorder.Body.String(), `"amount_sats":7`)
	menu := discoveryEndpoints(t, srv)
	require.Positive(t, menu["GET /stats"].Price)
	require.True(t, menu["GET /tx/{txid}/beef"].Varies)
	t.Run("covered by template", func(t *testing.T) {
		assertGatewayDiscovery(t, srv, doctor.StatusOK, doctor.StatusOK)
	})
	t.Run("template missing", func(t *testing.T) {
		hideDoctorDiscoveryEndpoints(t, "/tx/{txid}/beef")
		assertGatewayDiscovery(t, srv, doctor.StatusFail, doctor.StatusWarn)
	})
}

func TestGatewayDoctorIgnoresHiddenSidecarAndUngatedOverrides(t *testing.T) {
	srv := gatewayDiscoveryFixture(t, config.AllowOperator, "")
	srv.SetSidecars(sidecar.New(t.TempDir(), nil))
	addSidecar(t, srv, "hidden", func(e *sidecar.Entry) { e.PriceSats, e.Advertise = 9, false })
	// A positive override on a free public route or on a nonexistent queue
	// cannot cause a 402.
	srv.paymentGate.endpointPrices["/mesh/status"] = 10
	srv.paymentGate.endpointPrices["/q/missing"] = 10
	require.Empty(t, listedSidecars(t, srv))
	assertGatewayDiscovery(t, srv, doctor.StatusSkipped, doctor.StatusSkipped)
}
