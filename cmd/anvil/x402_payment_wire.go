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
// from its identity key. A node with no identity.wif or no wallet takes no
// payment, regardless of payment_satoshis.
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
