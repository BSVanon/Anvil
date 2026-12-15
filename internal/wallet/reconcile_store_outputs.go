package wallet

import (
	"context"
	"errors"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// outputRelinquisher is the wallet's canonical BRC-100 relinquishOutput.
// The toolbox wallet (*wallet.Wallet) is one: it unlinks the output from its
// basket and drops its row from the fundable index, unless an action in
// flight has reserved that row (go-wallet-toolbox v0.192.3,
// repo/outputs.go UnlinkOutputFromBasketByOutpoint).
type outputRelinquisher interface {
	RelinquishOutput(ctx context.Context, args sdk.RelinquishOutputArgs, originator string) (*sdk.RelinquishOutputResult, error)
}

var (
	errNoRelinquisher     = errors.New("the reconciler has no wallet to relinquish outputs with")
	errRelinquishPanicked = errors.New("relinquishing an output panicked")
	errRelinquishRefused  = errors.New("the wallet did not relinquish the output")
)

// reconcileStore is the reconciler's view of the node wallet's storage,
// with the wallet itself for relinquishOutput.
func (nw *NodeWallet) reconcileStore() providerReconcileStore {
	store := providerReconcileStore{provider: nw.provider}
	if nw.inner != nil { // never a typed nil
		store.relinquisher = nw.inner
	}
	return store
}

func (s providerReconcileStore) FailedPage(ctx context.Context, offset, limit int) ([]*entity.Transaction, error) {
	return s.provider.TransactionEntity().Read().Status().Equals(wdk.TxStatusFailed).Paged(limit, offset, false).Find(ctx)
}

func (s providerReconcileStore) FailedCount(ctx context.Context) (int64, error) {
	return s.provider.TransactionEntity().Read().Status().Equals(wdk.TxStatusFailed).Count(ctx)
}

func (s providerReconcileStore) TxOutputs(ctx context.Context, txRowID uint, offset, limit int) ([]*entity.Output, error) {
	return s.provider.OutputsEntity().Read().TransactionID().Equals(txRowID).Paged(limit, offset, false).Find(ctx)
}

// UserUTXOs reads the fundable-index rows of outputIDs, in chunks.
func (s providerReconcileStore) UserUTXOs(ctx context.Context, outputIDs []uint) (map[uint]*entity.UserUTXO, error) {
	return readUserUTXOs(ctx, s.provider, outputIDs)
}

func readUserUTXOs(ctx context.Context, provider *storage.Provider, outputIDs []uint) (map[uint]*entity.UserUTXO, error) {
	found := make(map[uint]*entity.UserUTXO, len(outputIDs))
	for start := 0; start < len(outputIDs); start += reconcileReadChunk {
		chunk := outputIDs[start:min(start+reconcileReadChunk, len(outputIDs))]
		rows, err := provider.UserUTXOEntity().Read().OutputID().In(chunk...).Find(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row != nil {
				found[row.OutputID] = row
			}
		}
	}
	return found, nil
}

// RelinquishOutput calls the wallet's relinquishOutput. A panic inside it is
// an error, as is an answer that does not say the output was relinquished.
func (s providerReconcileStore) RelinquishOutput(ctx context.Context, basket, txid string, vout uint32) (err error) {
	if s.relinquisher == nil {
		return errNoRelinquisher
	}
	hash, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = errRelinquishPanicked
		}
	}()
	result, err := s.relinquisher.RelinquishOutput(ctx, sdk.RelinquishOutputArgs{
		Basket: basket,
		Output: transaction.Outpoint{Txid: *hash, Index: vout},
	}, "anvil")
	if err != nil {
		return err
	}
	if result == nil || !result.Relinquished {
		return errRelinquishRefused
	}
	return nil
}
