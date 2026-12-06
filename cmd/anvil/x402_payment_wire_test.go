package main

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

const paymentTestWIF = "KwDiBf89QgGbjEhKnhXJuH7LrciVrZi3qYjgd9M7rFU74sHUHy8S"

// countedPaymentWallet counts calls to Wallet(), so a test can show
// wireX402Payment never reaches the wallet: deriving the payee script from
// the identity key needs no wallet method call.
type countedPaymentWallet struct {
	calls atomic.Int64
}

func (w *countedPaymentWallet) Wallet() sdkwallet.Interface {
	w.calls.Add(1)
	return nil
}

// PaymentScripts stands in for a started wallet's issued-script store; like
// *anvilwallet.NodeWallet it reports none for a nil wallet.
func (w *countedPaymentWallet) PaymentScripts() *anvilwallet.PaymentScriptStore {
	if w == nil {
		return nil
	}
	return &anvilwallet.PaymentScriptStore{}
}

func TestWireX402PaymentDerivesPayeeFromIdentity(t *testing.T) {
	wallet := &countedPaymentWallet{}
	sats, payee, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, paymentTestWIF, wallet)
	if err != nil {
		t.Fatal(err)
	}
	if sats != 100 || payee == "" || wallet.calls.Load() != 0 {
		t.Fatalf("got sats=%d payee=%q wallet_calls=%d, want sats=100, a payee script, and no wallet calls",
			sats, payee, wallet.calls.Load())
	}
}

// TestWireX402PaymentIgnoresRemovedSchemeSettings proves x402_proof_scheme,
// x402_mint_burst, x402_mints_per_minute and nonce_pool_size no longer change
// what this function returns: the same identity and wallet always derive the
// same price and payee script, whatever those settings are.
func TestWireX402PaymentIgnoresRemovedSchemeSettings(t *testing.T) {
	baseSats, basePayee, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, paymentTestWIF, &countedPaymentWallet{})
	if err != nil {
		t.Fatal(err)
	}
	changed := config.APIConfig{
		PaymentSatoshis: 100, X402ProofScheme: true, X402MintBurst: 7,
		X402MintsPerMinute: 3, NoncePoolSize: 5,
	}
	sats, payee, err := wireX402Payment(changed, paymentTestWIF, &countedPaymentWallet{})
	if err != nil {
		t.Fatal(err)
	}
	if sats != baseSats || payee != basePayee || payee == "" {
		t.Fatalf("removed scheme settings changed the result: base=(%d,%q) changed=(%d,%q)", baseSats, basePayee, sats, payee)
	}
}

// TestWireX402PaymentNoIdentityDisablesPayment: a missing identity key forces
// payment_satoshis to 0 and leaves the payee script empty, with a log line
// naming why. A wallet that failed to start disables payment too — see
// TestWireX402PaymentTypedNilWalletDisablesPayment.
func TestWireX402PaymentNoIdentityDisablesPayment(t *testing.T) {
	var logs bytes.Buffer
	oldWriter, oldFlags, oldPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(&logs)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	})

	sats, payee, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, "", &countedPaymentWallet{})
	if err != nil {
		t.Fatal(err)
	}
	if sats != 0 || payee != "" {
		t.Fatalf("got sats=%d payee=%q, want payment disabled", sats, payee)
	}
	if !strings.Contains(logs.String(), "payment gating DISABLED") {
		t.Fatalf("missing disabled log line: %q", logs.String())
	}
}

// TestWireX402PaymentTypedNilWalletDisablesPayment replaces the old
// TestWireX402PaymentTypedNilWalletIsTreatedAsPresent, which pinned the unsafe
// behaviour: production passes its *anvilwallet.NodeWallet, which is nil when
// the wallet failed to start, and that typed nil used to keep payment on with
// no wallet to record earnings. Both a nil test wallet and a real nil
// *anvilwallet.NodeWallet now turn the payment gate off, and /stats and doctor
// get the reason. countedPaymentWallet.Wallet() dereferences its receiver, so
// reaching the assertions also shows no Wallet() call happened.
func TestWireX402PaymentTypedNilWalletDisablesPayment(t *testing.T) {
	var nilWallet *countedPaymentWallet
	var nilNodeWallet *anvilwallet.NodeWallet
	cfg := &config.Config{API: config.APIConfig{PaymentSatoshis: 100}, Identity: config.IdentityConfig{WIF: paymentTestWIF}}
	for name, wallet := range map[string]paymentWallet{"test wallet": nilWallet, "node wallet": nilNodeWallet} {
		sats, payee, err := wireX402Payment(cfg.API, paymentTestWIF, wallet)
		if err != nil {
			t.Fatal(err)
		}
		if sats != 0 || payee != "" {
			t.Fatalf("%s: got sats=%d payee=%q, want payment disabled for a wallet that failed to start", name, sats, payee)
		}
		if got := paymentOffForAPI(cfg, wallet); got != api.PaymentOffNoEarnings {
			t.Fatalf("%s: payment-off reason = %q", name, got)
		}
	}
	if got := paymentOffForAPI(cfg, &countedPaymentWallet{}); got != "" {
		t.Fatalf("a started wallet reported payment off: %q", got)
	}
}

// newPaymentTestNodeWallet opens a real node wallet, whose issued-script store
// a priced test server needs, and closes it before its directory is removed.
func newPaymentTestNodeWallet(t *testing.T) *anvilwallet.NodeWallet {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	nodeWallet, err := anvilwallet.New(key.Wif(), t.TempDir(), nil, nil, nil, nil, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nodeWallet.Close)
	return nodeWallet
}

func TestWireX402PaymentInvalidWIFErrors(t *testing.T) {
	if _, _, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, "not-a-wif", &countedPaymentWallet{}); err == nil {
		t.Fatal("invalid identity WIF did not error")
	}
}
