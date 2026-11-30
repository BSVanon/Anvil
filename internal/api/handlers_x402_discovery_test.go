package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
)

// TestX402DiscoveryAdvertisesBroadcast verifies /broadcast is advertised in
// /.well-known/x402 after the switch to authOrPayBinary. Machine consumers
// (AI agents, wallets with x402 clients) rely on this discovery path to find
// and price endpoints; a missing entry means they can't auto-discover that
// /broadcast accepts payment.
func TestX402DiscoveryAdvertisesBroadcast(t *testing.T) {
	srv := testServer(t)

	req := httptest.NewRequest("GET", "/.well-known/x402", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	endpoints, ok := resp["endpoints"].([]interface{})
	if !ok {
		t.Fatal("expected endpoints array in x402 discovery")
	}

	found := false
	for _, e := range endpoints {
		em, _ := e.(map[string]interface{})
		if em["method"] == "POST" && em["path"] == "/broadcast" {
			found = true
			break
		}
	}
	if !found {
		t.Error("POST /broadcast missing from /.well-known/x402 endpoints — machine consumers cannot discover the x402-paid broadcast path")
	}
}

func TestDiscoveryContactIsOptional(t *testing.T) {
	srv := testServer(t)
	for _, path := range []string{"/.well-known/x402", "/.well-known/anvil"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		var result map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if _, ok := result["contact"]; ok {
			t.Fatalf("%s includes an empty contact", path)
		}
	}

	srv.contact = "mailto:node@example.test"
	for _, path := range []string{"/.well-known/x402", "/.well-known/anvil"} {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		var result map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if got := result["contact"]; got != "mailto:node@example.test" {
			t.Fatalf("%s contact = %v", path, got)
		}
	}
}

func TestDiscoveryContactFromTOML(t *testing.T) {
	for name, tomlText := range map[string]string{
		"configured": "[node]\ncontact = \"https://example.org/contact\"\n",
		"absent":     "[node]\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(tomlText))
			if err != nil {
				t.Fatal(err)
			}
			srv := testServerWithConfig(t, func(serverCfg *ServerConfig) {
				serverCfg.Contact = cfg.Node.Contact // same option cmd/anvil passes to NewServer
			})
			for _, path := range []string{"/.well-known/x402", "/.well-known/anvil"} {
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				var result map[string]interface{}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				contact, present := result["contact"]
				if cfg.Node.Contact == "" && present {
					t.Fatalf("%s includes empty contact %v", path, contact)
				}
				if cfg.Node.Contact != "" && (!present || contact != cfg.Node.Contact) {
					t.Fatalf("%s contact = %v, present=%v", path, contact, present)
				}
			}
		})
	}
}

// TestX402InfoAdvertisesBroadcast verifies the Calhooon-compatible
// /.well-known/x402-info endpoint also lists /broadcast.
func TestX402InfoAdvertisesBroadcast(t *testing.T) {
	srv := testServer(t)

	req := httptest.NewRequest("GET", "/.well-known/x402-info", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	endpoints, _ := resp["endpoints"].([]interface{})

	found := false
	for _, e := range endpoints {
		em, _ := e.(map[string]interface{})
		if em["method"] == "POST" && em["path"] == "/broadcast" {
			found = true
			break
		}
	}
	if !found {
		t.Error("POST /broadcast missing from /.well-known/x402-info endpoints")
	}
}

// TestX402InfoMarkdownDescribesRemovedProofHeader pins the public wording for
// a request that still carries X402-Proof: it never pays, and a valid payment
// sent alongside it is refused (payment.go, brc121.go, tip_credential.go).
func TestX402InfoMarkdownDescribesRemovedProofHeader(t *testing.T) {
	srv := testServer(t)

	req := httptest.NewRequest("GET", "/.well-known/x402-info", nil)
	req.Header.Set("Accept", "text/markdown")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"header is never verified and never pays",
		"`ERR_PROOF_PAYMENT_UNAVAILABLE`",
		"is refused rather than accepted",
		"`ERR_BRC121_MIXED_METHODS`",
		"Send one payment method per request",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("x402-info markdown missing %q", want)
		}
	}
	if strings.Contains(body, "never a credential") {
		t.Error("x402-info markdown still says X402-Proof is never a credential; carriesCredential counts it")
	}
}

// TestX402DiscoveryStatsPriceUsesOwnPath verifies the Low-severity pricing bug
// is fixed: /stats discovery must use priceForPath("/stats"), not the /status
// price. Catches regression if someone reuses the wrong path constant again.
func TestX402DiscoveryStatsPriceUsesOwnPath(t *testing.T) {
	// Build a server with a per-endpoint price override so the bug is
	// observable — distinct prices for /status and /stats.
	srv := testServer(t)
	srv.paymentGate = NewPaymentGate(PaymentGateConfig{
		PriceSats:      100,
		PayeeScriptHex: testPayeeScript(t),
		EndpointPrices: map[string]int{
			"/status": 10,
			"/stats":  50,
		},
	})
	srv.mux = http.NewServeMux()
	srv.routes()

	req := httptest.NewRequest("GET", "/.well-known/x402", nil)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	var resp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &resp)
	endpoints, _ := resp["endpoints"].([]interface{})

	for _, e := range endpoints {
		em, _ := e.(map[string]interface{})
		if em["path"] == "/stats" {
			// JSON numbers decode as float64
			price, _ := em["price"].(float64)
			if int(price) != 50 {
				t.Errorf("/stats price = %v, want 50 (bug: discovery was using /status price)", price)
			}
			return
		}
	}
	t.Error("/stats not present in x402 discovery endpoints")
}
