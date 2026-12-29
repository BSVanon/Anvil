package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/storage"
)

func TestAdminDoctorMapsMemberSyncAndRootOnlyResults(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Doctor: doctor.Inputs{
		Now: func() time.Time { return now },
	}}})
	srv.RegisterOperatorHealthCheck("overlay_member_sync", func() string { return "fixture unhealthy" })
	recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Healthy     bool            `json:"healthy"`
		GeneratedAt time.Time       `json:"generated_at"`
		Results     []doctor.Result `json:"results"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Healthy {
		t.Fatal("legacy unhealthy check did not make the report unhealthy")
	}
	if !response.GeneratedAt.Equal(now) {
		t.Fatalf("generated_at=%s, want %s", response.GeneratedAt, now)
	}
	assertDoctorStatus(t, response.Results, "overlay.member_sync", doctor.StatusWarn)
	assertDoctorStatus(t, response.Results, "process.orphan", doctor.StatusRootOnly)
	assertDoctorStatus(t, response.Results, "payment_paths.discovery", doctor.StatusSkipped)
	assertDoctorStatus(t, response.Results, "x402.discovery", doctor.StatusSkipped)
	assertDoctorStatus(t, response.Results, "brc121.offered", doctor.StatusSkipped)
	assertDoctorStatus(t, response.Results, "wallet.outputs", doctor.StatusSkipped)
	for _, id := range []string{"brc121.offered", "brc121.journal", "wallet.outputs", "wallet.balance"} {
		count := 0
		for _, result := range response.Results {
			if result.ID == id {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s rows = %d, want exactly one", id, count)
		}
	}
}

func TestAdminDoctorObservesPaymentDiscovery(t *testing.T) {
	tests := []struct {
		name          string
		serverPrice   int
		endpointPrice int
		configured    bool
		wantDiscovery doctor.Status
		wantX402      doctor.Status
	}{
		{name: "payments off", wantDiscovery: doctor.StatusSkipped, wantX402: doctor.StatusSkipped},
		{name: "configured without a live price", configured: true, wantDiscovery: doctor.StatusSkipped, wantX402: doctor.StatusSkipped},
		{name: "default price quotes on unlisted routes", serverPrice: 5, configured: true, wantDiscovery: doctor.StatusWarn, wantX402: doctor.StatusFail},
		{name: "published by live handler", endpointPrice: 5, configured: true, wantDiscovery: doctor.StatusOK, wantX402: doctor.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := NewServer(withEarnings(t, ServerConfig{AuthToken: "token", PaymentSatoshis: test.serverPrice, PayeeScriptHex: testPayeeScript(t),
				EndpointPrices: map[string]int{"/stats": test.endpointPrice}, Admin: AdminConfig{
					Doctor: doctor.Inputs{Configured: true, ConfigLoaded: true, PaymentsConfigured: test.configured},
				}}))
			recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
			if recorder.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			var response struct {
				Results []doctor.Result `json:"results"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			assertDoctorStatus(t, response.Results, "payment_paths.discovery", test.wantDiscovery)
			assertDoctorStatus(t, response.Results, "x402.discovery", test.wantX402)
		})
	}
}

func TestAdminDoctorHandlerPricedRoutes(t *testing.T) {
	concreteBEEFPath := "/tx/" + strings.Repeat("0", 64) + "/beef"
	tests := []struct {
		name          string
		activeStorage bool
		pricedRoute   string
		wantX402      doctor.Status
	}{
		{name: "inactive storage only", wantX402: doctor.StatusSkipped},
		{name: "active storage only", activeStorage: true, wantX402: doctor.StatusOK},
		{name: "another priced route published", pricedRoute: "/stats", wantX402: doctor.StatusOK},
		{name: "another priced route covered by template", pricedRoute: concreteBEEFPath, wantX402: doctor.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			publicURL := "https://node.invalid"
			floor := int(storage.AdvertFeeFloor(publicURL))
			prices := map[string]int{"/upload": floor, "/renew": floor}
			if test.pricedRoute != "" {
				prices[test.pricedRoute] = 5
			}
			srv := NewServer(withEarnings(t, ServerConfig{
				AuthToken: "token", PublicURL: publicURL, DataDir: t.TempDir(),
				PayeeScriptHex: testPayeeScript(t), EndpointPrices: prices,
				Admin: AdminConfig{Doctor: doctor.Inputs{Configured: true, ConfigLoaded: true}},
			}))
			if srv.paymentGate == nil {
				t.Fatal("expected a live payment gate")
			}
			opts := storage.Options{Enabled: true, PricePerGBMonthSats: 100000}
			if test.activeStorage {
				store, _ := newStorageTestStore(t, func(o *storage.Options) {
					o.PricePerGBMonthSats = opts.PricePerGBMonthSats
				})
				srv.SetStorage(store, store.Options())
			} else {
				srv.SetStorage(nil, opts)
			}
			if test.pricedRoute != "" {
				recorder := httptest.NewRecorder()
				srv.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, test.pricedRoute, nil))
				if recorder.Code != http.StatusPaymentRequired {
					t.Fatalf("GET %s status = %d, want 402", test.pricedRoute, recorder.Code)
				}
			}
			wantConfigured := test.wantX402 != doctor.StatusSkipped
			if got := srv.adminDoctorInputs().PaymentsConfigured; got != wantConfigured {
				t.Errorf("PaymentsConfigured = %t, want %t", got, wantConfigured)
			}
			recorder := tokenAdminRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
			if recorder.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			var response struct {
				Results []doctor.Result `json:"results"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			assertDoctorStatus(t, response.Results, "x402.discovery", test.wantX402)
		})
	}
}

func TestAdminDoctorObservesStatusCORS(t *testing.T) {
	srv := NewServer(ServerConfig{})
	srv.mux = http.NewServeMux()
	srv.mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	results := srv.adminDoctorLocalResults(context.Background())
	assertDoctorStatus(t, results, "api.cors", doctor.StatusWarn)

	srv.mux = http.NewServeMux()
	srv.mux.HandleFunc("GET /status", cors(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	results = srv.adminDoctorLocalResults(context.Background())
	assertDoctorStatus(t, results, "api.cors", doctor.StatusOK)
}

func TestAdminDoctorPreservesObservedBRC121NotOffered(t *testing.T) {
	payee := make([]byte, 25)
	payee[0], payee[1], payee[2], payee[23], payee[24] = 0x76, 0xa9, 0x14, 0x88, 0xac
	srv := NewServer(withEarnings(t, ServerConfig{PaymentSatoshis: 5, PayeeScriptHex: hex.EncodeToString(payee)}))
	results := srv.adminDoctorPaymentResults()
	for _, result := range results {
		if result.ID != "brc121.offered" {
			continue
		}
		if result.Status != doctor.StatusOK || result.Code != "" || result.Fields["enabled"] != false {
			t.Fatalf("observed offered:false = %#v, want ordinary observed result", result)
		}
		return
	}
	t.Fatal("brc121.offered result is absent")
}

func TestAdminDoctorReportsDeclaredReindexFromOverlayHealth(t *testing.T) {
	registry := health.New()
	registry.SuggestDeclaredReindex("tm_alpha")
	srv := NewServer(ServerConfig{Admin: AdminConfig{
		TopicBoot:   operations.State{Loaded: []operations.Entry{{Manager: "tm_alpha"}}},
		TopicHealth: registry,
	}})
	report := doctor.Collect(context.Background(), doctor.Inputs{
		LocalResults: srv.adminDoctorDeclaredReindexResults(),
	})
	result := doctorResultByID(t, report.Results, "overlay.declared_reindex")
	if result.Status != doctor.StatusWarn || result.Code != doctor.CodeDeclaredReindexRequired || result.Fields["topic"] != "tm_alpha" {
		t.Fatalf("declared reindex result=%#v", result)
	}
	if !report.Healthy {
		t.Fatal("declared reindex warning changed the documented healthy rule")
	}
}

func TestAdminDoctorDeclaredReindexIsClosedWhenNoTopicLoaded(t *testing.T) {
	srv := NewServer(ServerConfig{Admin: AdminConfig{TopicHealth: health.New()}})
	result := doctorResultByID(t, srv.adminDoctorDeclaredReindexResults(), "overlay.declared_reindex")
	if result.Status != doctor.StatusSkipped || result.Code != doctor.CodeNotConfigured {
		t.Fatalf("declared reindex result=%#v", result)
	}
}

func doctorResultByID(t *testing.T, results []doctor.Result, id string) doctor.Result {
	t.Helper()
	for _, result := range results {
		if result.ID == id {
			return result
		}
	}
	t.Fatalf("result %s is absent", id)
	return doctor.Result{}
}

func assertDoctorStatus(t *testing.T, results []doctor.Result, id string, want doctor.Status) {
	t.Helper()
	for _, result := range results {
		if result.ID == id {
			if result.Status != want {
				t.Fatalf("%s status=%s, want %s", id, result.Status, want)
			}
			return
		}
	}
	t.Fatalf("result %s is absent", id)
}
