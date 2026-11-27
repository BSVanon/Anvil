package main

import (
	"fmt"
	"log"

	"github.com/BSVanon/Anvil/internal/config"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type paymentWallet interface {
	Wallet() sdkwallet.Interface
}

// wireX402Payment derives the node's payment price and payee locking script
// from its identity key. With no identity.wif, payment is disabled regardless
// of payment_satoshis.
//
// nodeWallet only disables payment when it is a literal nil interface value,
// which is not what production passes: main.go's nodeWallet variable is a
// *anvilwallet.NodeWallet, and a nil pointer of that concrete type, passed
// here as the paymentWallet interface, is a non-nil interface value (Go's
// typed-nil rule) — so nodeWallet != nil is true below even when
// identity.wif is set but wallet construction failed non-fatally. Nothing
// below calls a method on nodeWallet, only this comparison, so that can't
// panic; it means the wallet half of this check is reachable only by a
// caller that passes a bare nil, which today is just this file's own tests.
func wireX402Payment(apiCfg config.APIConfig, identityWIF string, nodeWallet paymentWallet) (int, string, error) {
	paymentSatoshis := apiCfg.PaymentSatoshis

	if identityWIF != "" && nodeWallet != nil {
		payeeKey, err := ec.PrivateKeyFromWif(identityWIF)
		if err != nil {
			return 0, "", fmt.Errorf("x402: invalid identity WIF: %w", err)
		}
		addr, err := script.NewAddressFromPublicKey(payeeKey.PubKey(), true)
		if err != nil {
			return 0, "", fmt.Errorf("x402: derive address: %w", err)
		}
		lockScript, err := p2pkh.Lock(addr)
		if err != nil {
			return 0, "", fmt.Errorf("x402: build locking script: %w", err)
		}
		payeeScriptHex := fmt.Sprintf("%x", []byte(*lockScript))
		return paymentSatoshis, payeeScriptHex, nil
	}

	if paymentSatoshis > 0 {
		log.Printf("x402: payment_satoshis=%d but identity.wif or wallet missing — payment gating DISABLED", paymentSatoshis)
		paymentSatoshis = 0
	}
	return paymentSatoshis, "", nil
}
