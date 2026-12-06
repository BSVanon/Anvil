package channels

import (
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

func validateRestartWallet(ctx context.Context, store *Store, keyWallet KeyWallet) error {
	mismatches := 0
	for _, record := range store.Snapshot() {
		if record.State == StateClosed || record.State == StateRefunded {
			continue
		}
		payerKey, nodeKey, err := DeriveKeys(ctx, keyWallet, record.ChannelID, record.PayerIdentityKey)
		if err != nil || payerKey.ToDERHex() != record.PayerKey || nodeKey.ToDERHex() != record.NodeKey {
			mismatches++
		}
	}
	if mismatches != 0 {
		return fmt.Errorf("%d non-terminal channel records do not match the current wallet", mismatches)
	}
	return nil
}

func validateRestartProofs(ctx context.Context, store *Store, chain chaintracker.ChainTracker) error {
	invalid := 0
	for _, record := range store.Snapshot() {
		if record.State != StateActive {
			continue
		}
		tx, err := parseAtomicBEEF(ctx, record.ConfirmationBEEF, chain)
		if err != nil || tx.TxID().String() != record.DepositTxID {
			invalid++
			continue
		}
		if err := validateDeposit(tx, record, false); err != nil {
			invalid++
			continue
		}
		if depth, err := confirmedDepth(ctx, tx, chain); err != nil || depth < 1 {
			invalid++
		}
	}
	if invalid != 0 {
		return fmt.Errorf("%d active channel proofs do not match the current header chain", invalid)
	}
	return nil
}
