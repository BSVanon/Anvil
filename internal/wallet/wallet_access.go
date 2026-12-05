package wallet

import sdk "github.com/bsv-blockchain/go-sdk/wallet"

// Wallet returns the underlying wallet.Interface for use by other subsystems
// (e.g. gossip mesh auth). The caller must not close it — NodeWallet owns the lifecycle.
func (nw *NodeWallet) Wallet() sdk.Interface {
	return &broadcastAwareWallet{Wallet: nw.inner, broadcasts: nw.services.broadcasts}
}

// PaymentScripts returns the wallet-owned durable store of issued direct-pay
// scripts. It is nil for a wallet that failed to start (a nil *NodeWallet), so
// payment wiring can tell a missing wallet from a present one.
func (nw *NodeWallet) PaymentScripts() *PaymentScriptStore {
	if nw == nil {
		return nil
	}
	return nw.paymentScripts
}
