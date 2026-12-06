package channels

import (
	"context"
	"fmt"
	"sync"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (s *Service) channelLock(channelID string) *sync.Mutex {
	var hash uint32
	for i := 0; i < len(channelID); i++ {
		hash = hash*33 + uint32(channelID[i])
	}
	return &s.channelLocks[hash%uint32(len(s.channelLocks))]
}

func (s *Service) recheckProof(ctx context.Context, tx *transaction.Transaction) (bool, error) {
	if tx == nil || tx.MerklePath == nil {
		return false, nil
	}
	root, err := tx.MerklePath.ComputeRoot(tx.TxID())
	if err != nil {
		return false, fmt.Errorf("compute channel proof root: %w", err)
	}
	valid, err := s.chain.IsValidRootForHeight(ctx, root, tx.MerklePath.BlockHeight)
	if err != nil {
		return false, fmt.Errorf("recheck channel proof root: %w", err)
	}
	return valid, nil
}

func (s *Service) recheckRecordProof(ctx context.Context, record *Record) (bool, error) {
	normalized, err := beefnorm.Parse(record.ConfirmationBEEF)
	if err != nil || normalized == nil || normalized.Tx == nil {
		return false, fmt.Errorf("parse channel confirmation proof: %w", err)
	}
	return s.recheckProof(ctx, normalized.Tx)
}
