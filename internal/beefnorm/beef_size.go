package beefnorm

import (
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/util"
)

// AtomicBEEFSize counts the SDK's Atomic BEEF selection before allocating its output buffer.
// The SDK still owns serialization and validation. See BRC-95 (header),
// BRC-62 and BRC-96 (entries), and BRC-74 (binary proof encoding).
func AtomicBEEFSize(beef *transaction.Beef, subject chainhash.Hash) (int64, error) {
	if beef == nil || beef.Transactions[subject] == nil {
		return 0, fmt.Errorf("atomic BEEF subject %s is missing", subject.String())
	}
	size := int64(4 + chainhash.HashSize + 4) // Atomic header and BEEF version
	seen := make(map[chainhash.Hash]bool)
	bumps := make(map[int]int)
	pending := []chainhash.Hash{subject}
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entry := beef.Transactions[id]
		if seen[id] || entry == nil {
			continue
		}
		seen[id] = true
		size++ // entry format
		if entry.DataFormat == transaction.TxIDOnly {
			size += chainhash.HashSize
			continue
		}
		if entry.Transaction == nil {
			return 0, fmt.Errorf("atomic BEEF transaction %s is missing", id.String())
		}
		for _, input := range entry.Transaction.Inputs {
			if input == nil || input.SourceTXID == nil {
				return 0, fmt.Errorf("invalid atomic BEEF input")
			}
		}
		for _, output := range entry.Transaction.Outputs {
			if output == nil || output.LockingScript == nil {
				return 0, fmt.Errorf("invalid atomic BEEF output")
			}
		}
		size += int64(entry.Transaction.Size())
		if entry.DataFormat == transaction.RawTxAndBumpIndex {
			index := entry.BumpIndex
			if index < 0 || index >= len(beef.BUMPs) || beef.BUMPs[index] == nil {
				return 0, fmt.Errorf("invalid atomic BEEF BUMP index: %d", index)
			}
			bump := beef.BUMPs[index]
			remapped, ok := bumps[index]
			if !ok {
				remapped = len(bumps)
				bumps[index] = remapped
				proofSize, err := bumpSize(bump)
				if err != nil {
					return 0, err
				}
				size += proofSize
			}
			size += int64(util.VarInt(remapped).Length())
			if bumpContains(bump, id) {
				continue
			}
		}
		for _, input := range entry.Transaction.Inputs {
			pending = append(pending, *input.SourceTXID)
		}
	}
	size += int64(util.VarInt(len(seen)).Length() + util.VarInt(len(bumps)).Length())
	return size, nil
}

func bumpContains(bump *transaction.MerklePath, id chainhash.Hash) bool {
	if len(bump.Path) != 0 {
		for _, leaf := range bump.Path[0] {
			if leaf.Hash != nil && (leaf.Duplicate == nil || !*leaf.Duplicate) && *leaf.Hash == id {
				return true
			}
		}
	}
	return false
}

func bumpSize(bump *transaction.MerklePath) (int64, error) {
	if len(bump.Path) == 0 || len(bump.Path) > 255 {
		return 0, fmt.Errorf("invalid atomic BEEF BUMP path length: %d", len(bump.Path))
	}
	size := int64(util.VarInt(bump.BlockHeight).Length() + 1)
	for _, level := range bump.Path {
		size += int64(util.VarInt(len(level)).Length())
		for _, leaf := range level {
			if leaf == nil || (leaf.Hash == nil && (leaf.Duplicate == nil || !*leaf.Duplicate)) {
				return 0, fmt.Errorf("invalid atomic BEEF BUMP leaf")
			}
			size += int64(util.VarInt(leaf.Offset).Length() + 1)
			if leaf.Duplicate == nil || !*leaf.Duplicate {
				size += chainhash.HashSize
			}
		}
	}
	return size, nil
}
