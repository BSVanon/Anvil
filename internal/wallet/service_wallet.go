package wallet

import (
	"context"
	"time"

	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// serviceWallet is the node wallet's SDK view with the runtime abort of the
// node's own unsigned actions attached, for node services that recover their
// own failed wallet actions (the storage takedown recovery). It forwards to
// NodeWallet.AbortNodeUnsignedActions, which touches only actions that carry
// the node label and every label the caller gives.
type serviceWallet struct {
	*broadcastAwareWallet
	node *NodeWallet
}

// AbortNodeUnsignedActions forwards to the node wallet's runtime abort.
func (w *serviceWallet) AbortNodeUnsignedActions(ctx context.Context, minAge time.Duration, extraLabels ...string) (int, error) {
	return w.node.AbortNodeUnsignedActions(ctx, minAge, extraLabels...)
}

// ServiceWallet is Wallet() with AbortNodeUnsignedActions attached.
func (nw *NodeWallet) ServiceWallet() sdk.Interface {
	view := nw.Wallet()
	base, ok := view.(*broadcastAwareWallet)
	if !ok {
		return view
	}
	return &serviceWallet{broadcastAwareWallet: base, node: nw}
}
