package wallet

import (
	"context"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TxVerdict is the wallet's own verdict on one of its transactions, reduced to
// what a caller waiting on that transaction needs.
type TxVerdict int

const (
	// TxVerdictUnknown: the wallet has no row for the txid.
	TxVerdictUnknown TxVerdict = iota
	// TxVerdictPending: the row exists and is neither completed nor failed.
	TxVerdictPending
	// TxVerdictCompleted: the row is completed.
	TxVerdictCompleted
	// TxVerdictFailed: the row is failed.
	TxVerdictFailed
)

// TxVerdict reads the wallet's row for one txid: one bounded read, never a
// listing. A nil wallet reports TxVerdictUnknown.
func (nw *NodeWallet) TxVerdict(ctx context.Context, txid string) (TxVerdict, error) {
	if nw == nil || nw.provider == nil {
		return TxVerdictUnknown, nil
	}
	rows, err := providerReconcileStore{provider: nw.provider}.WalletTxs(ctx, []string{txid})
	if err != nil {
		return TxVerdictUnknown, err
	}
	row, ok := rows[txid]
	if !ok || row == nil {
		return TxVerdictUnknown, nil
	}
	switch row.Status {
	case wdk.TxStatusCompleted:
		return TxVerdictCompleted, nil
	case wdk.TxStatusFailed:
		return TxVerdictFailed, nil
	default:
		return TxVerdictPending, nil
	}
}
