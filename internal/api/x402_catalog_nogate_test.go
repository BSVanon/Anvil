package api

import (
	"net/http"
	"testing"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
)

// Priced storage with no payment gate (no usable payee) answers /upload and
// /renew 503, so discovery must not list them, least of all at price 0.
func TestX402CatalogOmitsPricedStorageRoutesWithoutPaymentGate(t *testing.T) {
	f := newStorageUploadFixtureWithServer(t, nil,
		func(o *filestorage.Options) { o.PricePerGBMonthSats = 100000 },
		func(cfg *ServerConfig) {
			cfg.DataDir = t.TempDir()
			cfg.EndpointPrices = map[string]int{"/upload": 209, "/renew": 209}
		})
	if f.srv.paymentGate != nil {
		t.Fatal("fixture has a payment gate; the probe needs none")
	}
	for key, entry := range discoveryEndpoints(t, f.srv) {
		if key == "POST /upload" || key == "POST /renew" {
			t.Errorf("unpayable priced route advertised as %s at price %v", key, entry.Price)
		}
	}
}

// A node with no wallet keeps a payment gate for app payments (passthrough or
// split, both on by default) after its own prices are stripped, but cannot
// mount the BRC-31 routes upload and renew sit behind, so both answer 503.
// Discovery lists neither there; a wallet node still lists both.
func TestX402CatalogOmitsStorageRoutesOnAppOnlyGate(t *testing.T) {
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.DataDir = t.TempDir()
		cfg.AllowPassthrough, cfg.AllowSplit = true, true
		cfg.PayeeScriptHex = testPayeeScript(t)
		cfg.EndpointPrices = map[string]int{"/upload": 209, "/renew": 209}
	})
	store, _ := newStorageTestStore(t, func(o *filestorage.Options) { o.PricePerGBMonthSats = 100000 })
	srv.SetStorage(store, store.Options())
	if srv.paymentGate == nil || srv.nodeWallet != nil || srv.storageStore() == nil {
		t.Fatalf("fixture: gate %v, wallet %v, storage %v; want an app-only gate, no wallet, storage on",
			srv.paymentGate != nil, srv.nodeWallet != nil, srv.storageStore() != nil)
	}
	for key, entry := range discoveryEndpoints(t, srv) {
		if key == "POST /upload" || key == "POST /renew" {
			t.Errorf("no-wallet node advertises %s at price %v, which answers 503", key, entry.Price)
		}
	}
	listed := discoveryEndpoints(t, newPaidStorageFixture(t, 100000).srv)
	for _, key := range []string{"POST /upload", "POST /renew"} {
		if _, ok := listed[key]; !ok {
			t.Errorf("wallet node does not list %s", key)
		}
	}
}

// A wallet node whose earnings are off, or that has no payment-script store,
// has its own payee stripped (payment_earnings_guard.go); passthrough keeps a
// gate for app payments, but a priced storage request answers 503. Discovery
// and the doctor's charged set list neither write; a node that takes its own
// payment still lists both.
func TestX402CatalogOmitsStorageRoutesWithoutNodePayee(t *testing.T) {
	writes := []string{"/upload", "/renew"}
	for name, configure := range map[string]func(*ServerConfig){
		"no payment scripts": func(cfg *ServerConfig) { cfg.Earnings.PaymentScripts = nil },
		"earnings off":       func(cfg *ServerConfig) { cfg.Earnings.PaymentOff = "earnings are off on this node" },
		"earnings on":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newPaidStorageFixtureWithConfig(t, 100000, func(cfg *ServerConfig) {
				cfg.AllowPassthrough = true
				if configure != nil {
					configure(cfg)
				}
			})
			if f.srv.paymentGate == nil || f.srv.nodeWallet == nil || !f.srv.messageboxBRC31 {
				t.Fatalf("fixture: gate %v, wallet %v, BRC-31 %v; want all", f.srv.paymentGate != nil, f.srv.nodeWallet != nil, f.srv.messageboxBRC31)
			}
			wantListed := configure == nil
			listed := discoveryEndpoints(t, f.srv)
			charged := f.srv.doctorChargedRoutes()
			for _, path := range writes {
				if _, ok := listed["POST "+path]; ok != wantListed {
					t.Errorf("discovery lists POST %s = %v, want %v", path, ok, wantListed)
				}
				if _, ok := charged[doctorPaidRoute{http.MethodPost, path}]; ok != wantListed {
					t.Errorf("doctor charges POST %s = %v, want %v", path, ok, wantListed)
				}
			}
		})
	}
}
