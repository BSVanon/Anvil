package wallet

import (
	"context"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

const (
	nodeActionOriginator = "anvil-node"
	// nodeActionAbortPage bounds one read of the node's unsigned actions;
	// nodeActionAbortPages bounds the passes.
	nodeActionAbortPage  = 100
	nodeActionAbortPages = 10
)

// AbortNodeUnsignedActions is the runtime abort: it aborts, by reference, only
// the unsigned actions that carry nodeaction.Label and every extra label
// given, and whose creation time is older than minAge. Their reserved outputs
// are spendable again. The age keeps it off work in flight (an action the node
// created a moment ago and is about to sign), and the labels keep it off an
// operator's action, so a caller that recovers its own failed action passes
// its own label and an age (the storage takedown recovery adopts it with its
// revocation label and a five-minute age). Startup does not use it; it uses
// AbortAllUnsignedActions. Returns the number aborted. The toolbox's
// ListActions reports an unsigned action with a zero txid and no reference, so
// the references and creation times are read from its transaction table
// (go-wallet-toolbox crud.Transaction), the same table the scanner reads.
func (nw *NodeWallet) AbortNodeUnsignedActions(ctx context.Context, minAge time.Duration, extraLabels ...string) (int, error) {
	return AbortNodeUnsignedWith(ctx, nw.provider, nw.inner, minAge, extraLabels...)
}

// AbortNodeUnsignedWith is AbortNodeUnsignedActions over a given storage
// provider and wallet: the one filter production runs, so a test with a real
// toolbox wallet exercises the same code. It adds nodeaction.Label to
// extraLabels.
func AbortNodeUnsignedWith(ctx context.Context, provider *storage.Provider, aborter ActionAborter, minAge time.Duration, extraLabels ...string) (int, error) {
	labels := append([]string{nodeaction.Label}, extraLabels...)
	return abortUnsigned(ctx, provider, aborter, time.Now().Add(-minAge), labels)
}

// ActionAborter is the part of the toolbox wallet that fails an action by
// reference.
type ActionAborter interface {
	AbortAction(ctx context.Context, args sdk.AbortActionArgs, originator string) (*sdk.AbortActionResult, error)
}

// AbortAllUnsignedActions aborts every unsigned action, the node's and an
// operator's, whatever its age. It runs once at startup, before the node
// creates any action: the toolbox keeps the pending-sign state in memory, so
// no unsigned action can be signed after a restart, and leaving one would
// keep its inputs reserved for good. Returns the number aborted.
func (nw *NodeWallet) AbortAllUnsignedActions(ctx context.Context) (int, error) {
	return abortUnsigned(ctx, nw.provider, nw.inner, time.Now().Add(time.Hour), nil)
}

// abortUnsigned aborts the unsigned actions carrying every label in labels
// (any, when none) that were created before cutoff. A row it leaves stays in
// the unsigned set, so the offset advances past it.
func abortUnsigned(ctx context.Context, provider *storage.Provider, aborter ActionAborter, cutoff time.Time, labels []string) (int, error) {
	aborted, left := 0, 0
	for pass := 0; pass < nodeActionAbortPages; pass++ {
		query := provider.TransactionEntity().Read().Status().Equals(wdk.TxStatusUnsigned)
		if len(labels) > 0 {
			query = query.Labels().ContainAll(labels...)
		}
		rows, err := query.Paged(nodeActionAbortPage, left, false).Find(ctx)
		if err != nil {
			return aborted, fmt.Errorf("list unsigned actions: %w", err)
		}
		for _, row := range rows {
			if row == nil || row.Reference == "" || !row.CreatedAt.Before(cutoff) {
				left++
				continue
			}
			result, err := aborter.AbortAction(ctx, sdk.AbortActionArgs{Reference: []byte(row.Reference)}, nodeActionOriginator)
			if err != nil {
				return aborted, fmt.Errorf("abort an unsigned action: %w", err)
			}
			if result == nil || !result.Aborted {
				return aborted, fmt.Errorf("abort an unsigned action: not aborted")
			}
			aborted++
		}
		if len(rows) < nodeActionAbortPage {
			return aborted, nil
		}
	}
	return aborted, nil
}
