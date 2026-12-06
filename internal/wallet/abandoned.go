package wallet

import (
	"context"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// abandonedActionSweeper is what the toolbox storage provider offers: it
// fails the unsigned actions it has held longer than its abandoned-action age
// and releases their inputs (AbortAbandoned, the fail_abandoned monitor task).
type abandonedActionSweeper interface {
	AbortAbandoned(ctx context.Context) error
}

// sweepingWallet is the node wallet's SDK view with the sweep attached, for
// node services that recover their own wallet actions after a restart.
type sweepingWallet struct {
	*broadcastAwareWallet
	sweeper abandonedActionSweeper
}

// AbortAbandoned runs the storage provider's abandoned-action sweep.
func (w *sweepingWallet) AbortAbandoned(ctx context.Context) error {
	return w.sweeper.AbortAbandoned(ctx)
}

// ServiceWallet is Wallet() with the storage provider's abandoned-action
// sweep attached, when the provider offers one.
func (nw *NodeWallet) ServiceWallet() sdk.Interface {
	view := nw.Wallet()
	base, ok := view.(*broadcastAwareWallet)
	sweeper, offers := nw.storage.(abandonedActionSweeper)
	if !ok || !offers {
		return view
	}
	return &sweepingWallet{broadcastAwareWallet: base, sweeper: sweeper}
}
