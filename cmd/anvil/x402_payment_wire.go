package main

import (
	"fmt"
	"log"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

type paymentWallet interface {
	Wallet() sdkwallet.Interface
	PaymentScripts() *anvilwallet.PaymentScriptStore
}

// paymentWalletReady reports whether the node wallet can record what the node
// earns. Production passes a *anvilwallet.NodeWallet that is nil when the
// wallet failed to start; boxed into this interface that nil pointer compares
// non-nil (Go's typed-nil rule), so the check asks the wallet for its issued
// script store, which a nil NodeWallet reports as nil.
func paymentWalletReady(nodeWallet paymentWallet) bool {
	return nodeWallet != nil && nodeWallet.PaymentScripts() != nil
}

// wireX402Payment derives the node's payment price and payee locking script
// from its identity key. With no identity.wif, or no node wallet able to
// record earnings, payment is disabled regardless of payment_satoshis: a paid
// gate is never built without the issued-script store and the wallet that
// inserts received payments into the earnings basket.
func wireX402Payment(apiCfg config.APIConfig, identityWIF string, nodeWallet paymentWallet) (int, string, error) {
	paymentSatoshis := apiCfg.PaymentSatoshis

	if identityWIF != "" && paymentWalletReady(nodeWallet) {
		payeeKey, err := ec.PrivateKeyFromWif(identityWIF)
		if err != nil {
			return 0, "", fmt.Errorf("x402: invalid identity WIF: %w", err)
		}
		addr, err := script.NewAddressFromPublicKey(payeeKey.PubKey(), chainnet.Active().MainnetAddresses())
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

// paymentOffForAPI names, for /stats and doctor, why a node with an identity
// and a configured price takes no payment: its wallet failed to start.
func paymentOffForAPI(cfg *config.Config, nodeWallet paymentWallet) string {
	if cfg.Identity.WIF != "" && hasConfiguredRoutePrice(cfg) && !paymentWalletReady(nodeWallet) {
		return api.PaymentOffNoEarnings
	}
	return ""
}
