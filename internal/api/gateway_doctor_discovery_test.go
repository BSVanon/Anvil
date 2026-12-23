package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/relay"
	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/stretchr/testify/require"
)

func gatewayDiscoveryFixture(t *testing.T, relayAllow, storageAllow string, admission ...CertificateAdmission) *Server {
	t.Helper()
	cfg, err := config.Parse([]byte(`
[node]
mode = "gateway"
[gateway]
enabled = true
api_ips = ["192.0.2.10"]
[mesh]
closed = true
[api]
payment_satoshis = 0
`))
	require.NoError(t, err)
	prices := map[string]int{"/relay/q": cfg.Relay.PriceSats}
	publicURL := ""
	if storageAllow == config.AllowOpen {
		publicURL = "https://storage.example"
	}
	if storageAllow != "" {
		floor := int(storage.AdvertFeeFloor(publicURL))
		prices["/upload"], prices["/renew"] = floor, floor
	}
	var certificates CertificateAdmission
	if len(admission) > 0 {
		certificates = admission[0]
	}
	srv := NewServer(withEarnings(t, ServerConfig{
		CertificateGate: certificates,
		AuthToken:       "token", NodeName: "gateway doctor fixture", PublicURL: publicURL, DataDir: t.TempDir(),
		PaymentSatoshis: cfg.API.PaymentSatoshis, PayeeScriptHex: testPayeeScript(t), EndpointPrices: prices,
		Admin: AdminConfig{Doctor: doctor.Inputs{
			Configured: true, ConfigLoaded: true, GatewayEnabled: true, MeshClosed: true, APIIPs: cfg.Gateway.APIIPs,
		}},
	}))
	require.NotNil(t, srv.paymentGate)
	require.True(t, cfg.Relay.Enabled)
	srv.SetRelay(relay.New(relay.Options{PriceSats: cfg.Relay.PriceSats}))
	if relayAllow != "" {
		srv.SetRelayAccess(relayAllow, nil)
	}
	if storageAllow != "" {
		store, _ := newStorageTestStore(t, func(opts *storage.Options) { opts.PricePerGBMonthSats = 100_000 })
		srv.SetStorage(store, store.Options())
		srv.SetStorageAccess(storageAllow, nil)
	}
	return srv
}

func gatewayDiscoveryBody(t *testing.T, srv *Server) []byte {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil))
	require.Equal(t, http.StatusOK, w.Code)
	return w.Body.Bytes()
}

func gatewayDiscoveryRows(t *testing.T, srv *Server) []byte {
	t.Helper()
	response := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	require.Equal(t, http.StatusOK, response.Code)
	var report struct{ Results []json.RawMessage }
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &report))
	var rows []json.RawMessage
	for _, raw := range report.Results {
		var row doctor.Result
		require.NoError(t, json.Unmarshal(raw, &row))
		if row.ID == "x402.discovery" || row.ID == "payment_paths.discovery" {
			rows = append(rows, raw)
		}
	}
	require.Len(t, rows, 2)
	return bytes.Join([][]byte{rows[0], rows[1], nil}, []byte("\n"))
}

func TestGatewayDoctorDiscoverySkipped(t *testing.T) {
	for _, storageAllow := range []string{"", config.AllowOperator} {
		t.Run("storage="+storageAllow, func(t *testing.T) {
			srv := gatewayDiscoveryFixture(t, "", storageAllow)
			rows := gatewayDiscoveryRows(t, srv)
			require.Equal(t, 2, countGatewayDiscoveryCode(rows, doctor.CodeNotConfigured), string(rows))
		})
	}
}

func countGatewayDiscoveryCode(rows []byte, code doctor.Code) int {
	dec := json.NewDecoder(bytes.NewReader(rows))
	count := 0
	for dec.More() {
		var row doctor.Result
		if dec.Decode(&row) == nil && row.Status == doctor.StatusSkipped && row.Code == code {
			count++
		}
	}
	return count
}

func TestGatewayDoctorOpenRelayAppearsInDiscovery(t *testing.T) {
	srv := gatewayDiscoveryFixture(t, config.AllowOpen, "")
	relayEndpoint, listed := discoveryEndpoints(t, srv)["POST /relay/q"]
	require.True(t, listed)
	require.EqualValues(t, 10, relayEndpoint.Price)
	rows := string(gatewayDiscoveryRows(t, srv))
	require.Contains(t, rows, `"id":"payment_paths.discovery","status":"ok"`)
	require.Contains(t, rows, `"id":"x402.discovery","status":"ok"`)
}

func TestGatewayDoctorStorageSellingPreservesBaseRows(t *testing.T) {
	srv := gatewayDiscoveryFixture(t, "", config.AllowOpen)
	require.Positive(t, discoveryEndpoints(t, srv)["POST /upload"].Price)
	want, err := os.ReadFile("testdata/gateway_doctor_paid_storage_4c46c4c2.jsonl")
	require.NoError(t, err)
	require.Equal(t, string(want), string(gatewayDiscoveryRows(t, srv)))
}

func TestGatewayDoctorDefaultRelayDiscoveryMatchesBase(t *testing.T) {
	for _, tc := range []struct{ name, storageAllow string }{
		{"gateway", ""}, {"paid_storage", config.AllowOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := gatewayDiscoveryFixture(t, "", tc.storageAllow)
			want, err := os.ReadFile("testdata/x402_default_relay_" + tc.name + "_4c46c4c2.json")
			require.NoError(t, err)
			require.Equal(t, string(want), string(gatewayDiscoveryBody(t, srv)))
		})
	}
}

func TestGatewayDoctorConcretePaidQueueReportsMissingDiscovery(t *testing.T) {
	q := newQueueRig(t, capbox.Options{}, nil)
	_, _, owner := newKeyWallet(t)
	pool := createTollPoolForWallet(t, q, owner, apiTollItem(1))
	id, _ := q.create(t, owner, map[string]any{
		"mode": capbox.ModePaid, "toll_sats": 25, "toll_pool_id": pool,
	})
	path := "/q/" + id
	q.ts.Close()
	gate := NewPaymentGate(PaymentGateConfig{
		EndpointPrices: map[string]int{path: 10, "/relay/q": 10},
		PayeeScriptHex: testPayeeScript(t), ARCClient: mockARCServer(t), DataDir: t.TempDir(),
	})
	require.NotNil(t, gate)
	q.srv.paymentGate = gate
	t.Cleanup(gate.close)
	q.srv.SetRelay(relay.New(relay.Options{PriceSats: 10}))
	q.ts = httptest.NewServer(q.srv.Handler())
	t.Cleanup(q.ts.Close)

	quote := quoteQueue(t, q, id)
	require.EqualValues(t, http.StatusOK, quote["_status"])
	require.EqualValues(t, 10, quote["node_fee_sats"])
	quoteID, _ := quote["quote_id"].(string)
	require.NotEmpty(t, quoteID)
	q.send(t, id, "", "unpaid", map[string]string{queueQuoteHeader: quoteID}).codeIs(t, http.StatusPaymentRequired, "ERR_PAYMENT_REQUIRED")
	require.NotContains(t, discoveryEndpoints(t, q.srv), "POST "+path)

	for _, relayAllow := range []string{config.AllowOperator, config.AllowOpen} {
		t.Run(relayAllow, func(t *testing.T) {
			q.srv.SetRelayAccess(relayAllow, nil)
			if relayAllow == config.AllowOpen {
				require.EqualValues(t, 10, discoveryEndpoints(t, q.srv)["POST /relay/q"].Price)
			}
			assertGatewayDiscovery(t, q.srv, doctor.StatusFail, doctor.StatusWarn)
		})
	}
}

func TestGatewayDoctorListedPaidRoutesRequireAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       string
		identities []string
		listed     bool
	}{
		{name: "empty", mode: config.AllowListed},
		{name: "nonempty", mode: config.AllowListed, identities: []string{"member"}, listed: true},
		{name: "open", mode: config.AllowOpen, listed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := gatewayDiscoveryFixture(t, config.AllowOpen, config.AllowOpen)
			srv.SetRelayAccess(tc.mode, tc.identities)
			srv.SetStorageAccess(tc.mode, tc.identities)
			menu := discoveryEndpoints(t, srv)
			for _, key := range []string{"POST /relay/q", "POST /upload", "POST /renew"} {
				entry, found := menu[key]
				if found != tc.listed {
					t.Errorf("%s listed = %t, want %t", key, found, tc.listed)
				}
				if tc.listed {
					require.Positive(t, entry.Price)
				}
			}
			if !tc.listed {
				rows := gatewayDiscoveryRows(t, srv)
				require.Equal(t, 2, countGatewayDiscoveryCode(rows, doctor.CodeNotConfigured), string(rows))
			}
		})
	}
}
