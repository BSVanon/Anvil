package main

import (
	"bytes"
	"log"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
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
// naming why. A missing wallet alone does not reach this path in production
// — see TestWireX402PaymentTypedNilWalletIsTreatedAsPresent.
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

// TestWireX402PaymentTypedNilWalletIsTreatedAsPresent pins production's real
// behaviour: main.go always passes its nodeWallet variable's static type
// (*anvilwallet.NodeWallet), never a bare nil, so a nil wallet there is a nil
// pointer boxed into the paymentWallet interface — which Go's nil-interface
// comparison treats as non-nil (the typed-nil gotcha). A nil
// *countedPaymentWallet stands in for that nil *anvilwallet.NodeWallet here.
// wireX402Payment never calls a method on nodeWallet, only compares it to
// nil, so nothing here can panic on a nil receiver — and this test proves
// that empirically rather than by inspection: countedPaymentWallet.Wallet()
// dereferences its receiver to count the call, so calling it on this nil
// pointer would itself panic, meaning this test reaching its assertions
// without panicking is proof no method call happened.
func TestWireX402PaymentTypedNilWalletIsTreatedAsPresent(t *testing.T) {
	var nilWallet *countedPaymentWallet
	sats, payee, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, paymentTestWIF, nilWallet)
	if err != nil {
		t.Fatal(err)
	}
	if sats != 100 || payee == "" {
		t.Fatalf("got sats=%d payee=%q, want payment still enabled: a typed-nil wallet is a non-nil interface value", sats, payee)
	}
}

func TestWireX402PaymentInvalidWIFErrors(t *testing.T) {
	if _, _, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, "not-a-wif", &countedPaymentWallet{}); err == nil {
		t.Fatal("invalid identity WIF did not error")
	}
}
