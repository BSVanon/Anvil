package wallet

import (
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
)

// broadcastAwareWallet is the wallet handle other subsystems get: the toolbox
// wallet, the node's broadcast coordinator, the pots lock, so a pot insertion
// made through it (internalizeBasketOutput) serializes with the scanner and
// Withdraw, and the header store as chain tracker for VerifyAtomicBEEF
// (beef_verify.go).
type broadcastAwareWallet struct {
	*wallet.Wallet
	broadcasts *walletBroadcastCoordinator
	pots       *potsLock
	chain      chaintracker.ChainTracker
}

// RecordBroadcastAcceptance lets a caller that independently obtained a
// bound network acceptance make the wallet's duplicate post monotonic.
func (w *broadcastAwareWallet) RecordBroadcastAcceptance(txid string) {
	w.broadcasts.recordAccepted(txid)
}

func (w *broadcastAwareWallet) LockPots()   { w.pots.Lock() }
func (w *broadcastAwareWallet) UnlockPots() { w.pots.Unlock() }

// Wallet returns the underlying wallet.Interface for use by other subsystems
// (e.g. gossip mesh auth). The caller must not close it — NodeWallet owns the lifecycle.
func (nw *NodeWallet) Wallet() sdk.Interface {
	return &broadcastAwareWallet{Wallet: nw.inner, broadcasts: nw.services.broadcasts, pots: nw.pots, chain: nw.services}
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
