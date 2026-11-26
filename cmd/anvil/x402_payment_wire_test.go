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

// TestWireX402PaymentNoIdentityOrWalletDisablesPayment: missing either the
// identity key or the wallet forces payment_satoshis to 0 and leaves the
// payee script empty, with a log line naming why.
func TestWireX402PaymentNoIdentityOrWalletDisablesPayment(t *testing.T) {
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

	for _, tc := range []struct {
		name   string
		wif    string
		wallet paymentWallet
	}{
		{name: "no identity.wif", wif: "", wallet: &countedPaymentWallet{}},
		{name: "no wallet", wif: paymentTestWIF, wallet: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			sats, payee, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, tc.wif, tc.wallet)
			if err != nil {
				t.Fatal(err)
			}
			if sats != 0 || payee != "" {
				t.Fatalf("got sats=%d payee=%q, want payment disabled", sats, payee)
			}
			if !strings.Contains(logs.String(), "payment gating DISABLED") {
				t.Fatalf("missing disabled log line: %q", logs.String())
			}
		})
	}
}

func TestWireX402PaymentInvalidWIFErrors(t *testing.T) {
	if _, _, err := wireX402Payment(config.APIConfig{PaymentSatoshis: 100}, "not-a-wif", &countedPaymentWallet{}); err == nil {
		t.Fatal("invalid identity WIF did not error")
	}
}
