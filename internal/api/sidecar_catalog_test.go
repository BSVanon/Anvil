package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/stretchr/testify/require"
)

type listedSidecar struct {
	Price       int64  `json:"price"`
	Description string `json:"description"`
	Note        string `json:"note"`
	Varies      bool   `json:"price_varies"`
	Maximum     bool   `json:"price_is_maximum"`
	Minimum     bool   `json:"price_is_minimum"`
}

func listedSidecars(t *testing.T, srv *Server) map[string]listedSidecar {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var body struct {
		Endpoints []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			listedSidecar
		} `json:"endpoints"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	out := map[string]listedSidecar{}
	for _, e := range body.Endpoints {
		if strings.HasPrefix(e.Path, "/svc/") {
			out[e.Method+" "+e.Path] = e.listedSidecar
		}
	}
	return out
}

func addSidecar(t *testing.T, srv *Server, name string, configure func(*sidecar.Entry)) {
	t.Helper()
	entry := sidecar.DefaultEntry(name, "http://127.0.0.1:1")
	configure(&entry)
	require.NoError(t, srv.sidecars.Add(entry))
}

// /.well-known/x402 lists each advertised priced side-car per method at
// /svc/<name>/...: a fixed one at its price, a pricing=sidecar one at its
// max_price_sats marked price_varies and price_is_maximum. A free or
// unadvertised side-car is not listed.
func TestX402ListsPricedSidecars(t *testing.T) {
	f := newPaidSidecarFixture(t, func(e *sidecar.Entry) { e.PriceSats, e.Description = 410, "Fixture service" }, nil)
	f.srv.paymentGate.arcClient = usePaymentTransport(t, nil)
	addSidecar(t, f.srv, "dyn", dynamicPricing(100))
	addSidecar(t, f.srv, "pub", func(e *sidecar.Entry) { e.Auth, e.PriceSats, e.Methods = "none", 7, []string{"PUT"} })
	addSidecar(t, f.srv, "hidden", func(e *sidecar.Entry) { e.PriceSats, e.Advertise = 9, false })
	addSidecar(t, f.srv, "free", func(*sidecar.Entry) {})
	want := map[string]listedSidecar{
		"GET /svc/x/...":    {Price: 410, Description: "Fixture service", Note: sidecarFixedNote},
		"POST /svc/x/...":   {Price: 410, Description: "Fixture service", Note: sidecarFixedNote},
		"GET /svc/dyn/...":  {Price: 100, Description: sidecarDefaultDescription, Note: sidecarDynamicNote, Varies: true, Maximum: true},
		"POST /svc/dyn/...": {Price: 100, Description: sidecarDefaultDescription, Note: sidecarDynamicNote, Varies: true, Maximum: true},
		"PUT /svc/pub/...":  {Price: 7, Description: sidecarDefaultDescription, Note: sidecarFixedNote},
	}
	require.Equal(t, want, listedSidecars(t, f.srv))
}

// The catalog test's rule for /svc/{name}/...: a side-car route is
// handler-priced, so its listing carries the entry's own price, not the
// gate's route price, and adding one leaves every scanned paid route listed
// at the gate's price.
func TestX402CatalogTreatsSidecarRoutesAsHandlerPriced(t *testing.T) {
	srv := catalogServer(t, true)
	srv.paymentGate.arcClient = usePaymentTransport(t, nil)
	srv.SetSidecars(sidecar.New(t.TempDir(), nil))
	addSidecar(t, srv, "pub", func(e *sidecar.Entry) { e.Auth, e.PriceSats = "none", 7 })
	for _, gap := range catalogGaps(srv, paidRoutesFromSource(t), discoveryEndpoints(t, srv)) {
		t.Error(gap)
	}
	listed := listedSidecars(t, srv)
	for _, method := range []string{"GET", "POST"} {
		entry, ok := listed[method+" /svc/pub/..."]
		require.True(t, ok, method)
		require.EqualValues(t, 7, entry.Price, "handler price")
		require.NotEqual(t, srv.paymentGate.priceForPath("/svc/pub/a"), int(entry.Price), "not the gate's route price")
	}
	// Where the route could not take payment it is not listed: no BRC-31 on
	// this node for an auth=brc31 entry, no BRC-105 for a pricing=sidecar one.
	addSidecar(t, srv, "authed", func(e *sidecar.Entry) { e.PriceSats = 5 })
	addSidecar(t, srv, "dyn", dynamicPricing(100))
	require.Len(t, listedSidecars(t, srv), 2)
}

// Doctor's x402.discovery passes with priced side-cars configured, on a node
// whose only other gate prices are for storage it does not sell (which alone
// leave the check skipped).
func TestAdminDoctorX402DiscoveryWithPricedSidecars(t *testing.T) {
	publicURL := "https://node.invalid"
	floor := int(storage.AdvertFeeFloor(publicURL))
	srv := NewServer(withEarnings(t, ServerConfig{
		AuthToken: "token", PublicURL: publicURL, DataDir: t.TempDir(), PayeeScriptHex: testPayeeScript(t),
		EndpointPrices: map[string]int{"/upload": floor, "/renew": floor},
		Admin:          AdminConfig{Doctor: doctor.Inputs{Configured: true, ConfigLoaded: true}},
	}))
	t.Cleanup(srv.Close)
	srv.SetStorage(nil, storage.Options{Enabled: true, PricePerGBMonthSats: 100000})
	report := func() []doctor.Result {
		recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
		require.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Results []doctor.Result `json:"results"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		return response.Results
	}
	assertDoctorStatus(t, report(), "x402.discovery", doctor.StatusSkipped)
	srv.SetSidecars(sidecar.New(t.TempDir(), nil))
	addSidecar(t, srv, "free", func(*sidecar.Entry) {})
	assertDoctorStatus(t, report(), "x402.discovery", doctor.StatusSkipped)
	addSidecar(t, srv, "paid", func(e *sidecar.Entry) { e.PriceSats = 5 })
	assertDoctorStatus(t, report(), "x402.discovery", doctor.StatusOK)
	addSidecar(t, srv, "dyn", dynamicPricing(100))
	results := report()
	assertDoctorStatus(t, results, "x402.discovery", doctor.StatusOK)
	for _, result := range results {
		if result.ID == "x402.discovery" {
			require.Equal(t, true, result.Fields["present"])
		}
	}
	require.NoError(t, srv.sidecars.Remove("paid"))
	assertDoctorStatus(t, report(), "x402.discovery", doctor.StatusOK)
}

// Without a priced, advertised side-car the discovery document is byte for
// byte what it is with no side-car registry at all.
func TestX402DiscoveryUnchangedWithoutPricedSidecars(t *testing.T) {
	srv := catalogServer(t, true)
	body := func() string {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil))
		return w.Body.String()
	}
	want := body()
	srv.SetSidecars(sidecar.New(t.TempDir(), nil))
	require.Equal(t, want, body())
	addSidecar(t, srv, "free", func(e *sidecar.Entry) { e.Auth = "none" })
	addSidecar(t, srv, "hidden", func(e *sidecar.Entry) { e.Auth, e.PriceSats, e.Advertise = "none", 9, false })
	require.Equal(t, want, body())
}

// A challenge with no price binding (every route but a pricing=sidecar
// side-car's) writes the prefix journal exactly as before: no price or scope
// field in its issue record.
func TestBRC105UnboundIssueRecordIsUnchanged(t *testing.T) {
	store, err := openBRC105PrefixStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.close() })
	require.NoError(t, store.issue("prefix", "identity"))
	journal, err := os.ReadFile(store.path)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(journal)), "\n")
	require.Len(t, lines, 2)
	_, payload, _ := strings.Cut(lines[1], " ")
	previous := struct {
		Op       string `json:"op"`
		Prefix   string `json:"prefix"`
		Expires  int64  `json:"expires,omitempty"`
		Identity string `json:"identity,omitempty"`
		TxID     string `json:"txid,omitempty"`
	}{Op: "issue", Prefix: "prefix", Expires: store.entries["prefix"].expires.UnixNano(), Identity: "identity"}
	encoded, err := json.Marshal(previous)
	require.NoError(t, err)
	require.Equal(t, string(encoded), payload)
	_, bound := store.boundPrice("prefix", "any")
	require.False(t, bound)
}
