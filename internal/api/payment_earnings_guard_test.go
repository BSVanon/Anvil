package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// newEarningsTestWallet opens a real node wallet whose issued-script store a
// priced server needs. It is closed, with its background work, before the
// temporary directory is removed.
func newEarningsTestWallet(t *testing.T) *anvilwallet.NodeWallet {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	nw, err := anvilwallet.New(key.Wif(), t.TempDir(), nil, nil, nil, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nw.Close)
	return nw
}

// withEarnings gives a priced test server config the node wallet and issued
// script store every paid gate now needs.
func withEarnings(t *testing.T, cfg ServerConfig) ServerConfig {
	t.Helper()
	nw := newEarningsTestWallet(t)
	if cfg.Wallet == nil {
		cfg.Wallet = nw.Wallet()
	}
	cfg.Earnings.PaymentScripts = nw.PaymentScripts()
	return cfg
}

// A priced server that could not record what it earns builds no paid gate:
// its routes take no payment, and /stats and the admin doctor say why.
func TestPricedServerWithoutEarningsTakesNoPayment(t *testing.T) {
	nw := newEarningsTestWallet(t)
	cases := map[string]ServerConfig{
		"no wallet":       {},
		"no script store": {Wallet: wallet.NewTestWalletForRandomKey(t)},
		"no store, endpoint price": {
			Wallet: wallet.NewTestWalletForRandomKey(t), PaymentSatoshis: -1,
			EndpointPrices: map[string]int{"/status": 5},
		},
		"wiring reported a failed wallet": {Wallet: nw.Wallet(), Earnings: EarningsServerConfig{
			PaymentScripts: nw.PaymentScripts(), PaymentOff: PaymentOffNoEarnings,
		}},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if cfg.PaymentSatoshis == 0 {
				cfg.PaymentSatoshis = 100
			} else if cfg.PaymentSatoshis < 0 {
				cfg.PaymentSatoshis = 0
			}
			cfg.PayeeScriptHex = testPayeeScript(t)
			srv := testServerWithConfig(t, func(c *ServerConfig) {
				c.Wallet, c.Earnings = cfg.Wallet, cfg.Earnings
				c.PaymentSatoshis, c.PayeeScriptHex, c.EndpointPrices = cfg.PaymentSatoshis, cfg.PayeeScriptHex, cfg.EndpointPrices
			})
			t.Cleanup(srv.Close)
			if srv.paymentGate != nil && srv.paymentGate.priceForPath("/status") > 0 {
				t.Fatalf("a paid gate was built without earnings: price=%d", srv.paymentGate.priceForPath("/status"))
			}
			req := httptest.NewRequest(http.MethodGet, "/stats", nil)
			req.Header.Set("Authorization", "Bearer test-token")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			var stats struct {
				BRC121 map[string]any `json:"brc121"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
				t.Fatal(err)
			}
			if stats.BRC121["offered"] != false || stats.BRC121["reason"] != PaymentOffNoEarnings {
				t.Fatalf("/stats payment view = %#v", stats.BRC121)
			}
			found := false
			for _, result := range srv.adminDoctorPaymentResults() {
				if result.ID == "brc121.offered" {
					found = result.Status == doctor.StatusFail && result.Summary == PaymentOffNoEarnings
				}
			}
			if !found {
				t.Fatalf("admin doctor does not report why payment is off: %#v", srv.adminDoctorPaymentResults())
			}
		})
	}

	srv := NewServer(withEarnings(t, ServerConfig{PaymentSatoshis: 100, PayeeScriptHex: testPayeeScript(t)}))
	t.Cleanup(srv.Close)
	if srv.paymentGate == nil || srv.paymentGate.priceForPath("/status") != 100 || srv.paymentOff != "" {
		t.Fatalf("a server with earnings did not build its paid gate: off=%q", srv.paymentOff)
	}
}
