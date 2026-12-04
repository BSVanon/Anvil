package api

import (
	"bytes"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	"github.com/bsv-blockchain/go-sdk/auth"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func verifiedOutputAmount(outputs []capbox.PaidOutput, script []byte) uint64 {
	for _, out := range outputs {
		if bytes.Equal(out.Script, script) {
			return out.Satoshis
		}
	}
	return 0
}

func TestBRC121PaidRouteCarriesOwnerTollOutput(t *testing.T) {
	fixture := newBRC121Fix(t, 10)
	toll := apiTollScript(t)
	headers := fixture.payment(t, 10, brc121Pay{extra: []paidOut{{script: hex.EncodeToString(toll), sats: 25}}})
	req := httptest.NewRequest(http.MethodPost, "/q/paid", nil)
	req.RemoteAddr = "192.0.2.9:1234"
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	fixture.pg.Middleware(func(w http.ResponseWriter, r *http.Request) {
		if got := verifiedOutputAmount(verifiedOutputs(r), toll); got != 25 {
			t.Errorf("BRC-121 toll output = %d", got)
		}
		w.WriteHeader(http.StatusOK)
	})(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("BRC-121 paid route = %d %s", w.Code, w.Body.String())
	}
}

func TestBRC105PaidRouteCarriesOwnerTollOutput(t *testing.T) {
	root, _ := ec.NewPrivateKey()
	node := newBRC105ToolboxWallet(t, root)
	gate := NewPaymentGate(PaymentGateConfig{
		PriceSats: 10, PayeeScriptHex: testPayeeScript(t), Wallet: node, DataDir: t.TempDir(),
	})
	defer gate.close()
	toll := apiTollScript(t)
	authMW := middleware.NewAuth(node,
		middleware.WithAuthAllowUnauthenticated(),
		middleware.WithAuthSessionManager(auth.NewSessionManager()),
	)
	server := httptest.NewServer(authMW.HTTPHandler(http.HandlerFunc(gate.Middleware(func(w http.ResponseWriter, r *http.Request) {
		if got := verifiedOutputAmount(verifiedOutputs(r), toll); got != 25 {
			t.Errorf("BRC-105 toll output = %d", got)
		}
		w.WriteHeader(http.StatusOK)
	}))))
	defer server.Close()

	clientBase := wallet.NewTestWalletForRandomKey(t)
	clientWallet := &brc105BuildingWallet{
		Interface: clientBase, payer: newBRC121Payer(), mode: brc105BuiltValid,
		extra: []paidOut{{script: hex.EncodeToString(toll), sats: 25}},
	}
	client := authhttp.New(clientWallet, authhttp.WithoutLogging())
	response := brc105Fetch(t, client, server.URL+"/q/paid", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("BRC-105 paid route = %d", response.StatusCode)
	}
}
