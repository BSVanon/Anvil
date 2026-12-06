package api

import (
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
