package channels

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

func parseAtomicBEEF(ctx context.Context, raw []byte, chain chaintracker.ChainTracker) (*transaction.Transaction, error) {
	normalized, err := beefnorm.Parse(raw)
	if err != nil || normalized == nil || normalized.Format != transaction.ATOMIC_BEEF || normalized.Tx == nil || normalized.Subject == nil {
		return nil, fmt.Errorf("parse Atomic BEEF: %w", err)
	}
	if err := normalized.Unbacked(); err != nil {
		return nil, fmt.Errorf("Atomic BEEF ancestry: %w", err)
	}
	verifyCtx, cancel := context.WithTimeout(ctx, routeguard.VerifyBudget)
	defer cancel()
	valid, err := spv.Verify(verifyCtx, normalized.Tx, chain, nil)
	if err != nil || !valid {
		return nil, fmt.Errorf("verify Atomic BEEF: %w", err)
	}
	return normalized.Tx, nil
}

func validateDeposit(tx *transaction.Transaction, record *Record, requireSourceOutputs bool) error {
	if tx.Version != TransactionVersion {
		return fmt.Errorf("deposit version must be 1")
	}
	if len(tx.Inputs) == 0 || int(record.DepositVout) >= len(tx.Outputs) {
		return fmt.Errorf("deposit input or channel output missing")
	}
	for i, input := range tx.Inputs {
		if input == nil || input.SequenceNumber != FinalSequence {
			return fmt.Errorf("deposit input %d is not final", i)
		}
		if requireSourceOutputs {
			spent := input.SourceTxOutput()
			if spent == nil || spent.LockingScript == nil || !spent.LockingScript.IsP2PKH() {
				return fmt.Errorf("deposit input %d is not P2PKH", i)
			}
		}
		if input.UnlockingScript == nil {
			return fmt.Errorf("deposit input %d has no signature", i)
		}
		chunks, err := input.UnlockingScript.Chunks()
		if err != nil || len(chunks) != 2 || len(chunks[0].Data) == 0 || !p2pkhUnlockKey(chunks[1].Data) {
			return fmt.Errorf("deposit input %d is not a P2PKH unlock", i)
		}
		if err := validateTransactionSignature(chunks[0].Data); err != nil {
			return fmt.Errorf("deposit input %d: %w", i, err)
		}
	}
	payer, err := hex.DecodeString(record.PayerKey)
	if err != nil {
		return err
	}
	node, err := hex.DecodeString(record.NodeKey)
	if err != nil {
		return err
	}
	wantScript, err := ChannelScript(payer, node)
	if err != nil {
		return err
	}
	output := tx.Outputs[record.DepositVout]
	if output == nil || output.LockingScript == nil || output.Satoshis != record.DepositValue || !output.LockingScript.Equals(wantScript) {
		return fmt.Errorf("channel output does not match open terms")
	}
	return nil
}

func p2pkhUnlockKey(key []byte) bool {
	if compressedKey(key) {
		return true
	}
	if len(key) != 65 || key[0] != 0x04 {
		return false
	}
	_, err := ec.ParsePubKey(key)
	return err == nil
}

func confirmedDepth(ctx context.Context, tx *transaction.Transaction, chain chaintracker.ChainTracker) (uint32, error) {
	if tx == nil || tx.MerklePath == nil {
		return 0, fmt.Errorf("deposit is unconfirmed")
	}
	tip, err := chain.CurrentHeight(ctx)
	if err != nil || tip < tx.MerklePath.BlockHeight {
		return 0, fmt.Errorf("deposit proof is ahead of the node tip")
	}
	return tip - tx.MerklePath.BlockHeight + 1, nil
}
