package channels

import (
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// owesEarnings reports a closed record whose node output is not yet inserted
// or refused-marked and that pays the node: it still needs the node key, so it
// is bound to the wallet like a live record (K4). A return (no node output)
// owes nothing. A close whose output cannot be read is treated as owing.
func owesEarnings(record *Record) bool {
	if record.State != StateClosed || record.EarningsInserted || record.EarningsRefused {
		return false
	}
	pays, err := closePaysNode(record)
	return err != nil || pays
}

func validateRestartWallet(ctx context.Context, store *Store, keyWallet KeyWallet) error {
	mismatches := 0
	for _, record := range store.Snapshot() {
		if record.State == StateRefunded {
			continue
		}
		if record.State == StateClosed && !owesEarnings(record) {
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

// markRestartProofs rechecks every active channel's stored proof against the
// current header chain at startup (CH2-P5). A proof that no longer matches
// does not stop the node: the channel is marked awaiting-confirmation with the
// proof kept, so creditLocked re-credits it from the kept proof once the
// headers hold it again, or from a fresh proof. Only a failed write is an
// error, because the mark must be durable before the node serves.
func markRestartProofs(ctx context.Context, store *Store, chain chaintracker.ChainTracker) (int, error) {
	marked := 0
	for _, entry := range store.Snapshot() {
		if entry.State != StateActive {
			continue
		}
		record, ok := store.Get(entry.ChannelID)
		if !ok {
			continue
		}
		if store.IsUnavailable(entry.ChannelID) {
			return marked, fmt.Errorf("read channel %s for recheck", entry.ChannelID)
		}
		if keptProofVerifies(ctx, record, chain) {
			continue
		}
		_, err := store.Update(record.ChannelID, func(next *Record) error {
			if next.State == StateActive {
				next.State = StateAwaitingConfirmation
			}
			return nil
		})
		if err != nil {
			return marked, fmt.Errorf("mark channel %s for recheck: %w", record.ChannelID, err)
		}
		marked++
		store.warn("channel proof no longer matches the header chain; the channel awaits confirmation until it does",
			"channel", record.ChannelID)
	}
	return marked, nil
}

// keptProofVerifies reports whether the record's stored confirmation proof
// still verifies against chain with at least one confirmation.
func keptProofVerifies(ctx context.Context, record *Record, chain chaintracker.ChainTracker) bool {
	if len(record.ConfirmationBEEF) == 0 {
		return false
	}
	tx, err := parseAtomicBEEF(ctx, record.ConfirmationBEEF, chain)
	if err != nil || tx.TxID().String() != record.DepositTxID {
		return false
	}
	if err := validateDeposit(tx, record, false); err != nil {
		return false
	}
	depth, err := confirmedDepth(ctx, tx, chain)
	return err == nil && depth >= 1
}

// RecheckPending counts channels whose stored proof awaits the header chain
// again: marked at startup or deactivated by a reorg with the proof kept.
func (s *Service) RecheckPending() int {
	count := 0
	for _, record := range s.store.admissionSnapshot() {
		if record.State == StateAwaitingConfirmation && record.KeptProof {
			count++
		}
	}
	return count
}
