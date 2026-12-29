package main

import (
	"context"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// Embed the concrete store so an observer preserves the engine's optional
// storage capabilities. Install before serving, and leave it in place until close.
type faultStorageObserver struct {
	*anvilstorage.Storage
	afterAppliedRead func(context.Context, *overlay.AppliedTransaction, bool) error
	afterInsert      func(string, *chainhash.Hash, error)
	finalize         func(context.Context, *overlay.AppliedTransaction) error
}

func (s *faultStorageObserver) DoesAppliedTransactionExist(ctx context.Context, tx *overlay.AppliedTransaction) (bool, error) {
	applied, err := s.Storage.DoesAppliedTransactionExist(ctx, tx)
	if err == nil && s.afterAppliedRead != nil {
		err = s.afterAppliedRead(ctx, tx, applied)
	}
	return applied, err
}

func (s *faultStorageObserver) InsertOutputs(ctx context.Context, topic string, id *chainhash.Hash, outputs []uint32, parents []*transaction.Outpoint, beef *transaction.Beef, ancillary []*chainhash.Hash) error {
	err := s.Storage.InsertOutputs(ctx, topic, id, outputs, parents, beef, ancillary)
	if s.afterInsert != nil {
		s.afterInsert(topic, id, err)
	}
	return err
}

func (s *faultStorageObserver) InsertAppliedTransaction(ctx context.Context, tx *overlay.AppliedTransaction) error {
	if s.finalize != nil {
		return s.finalize(ctx, tx)
	}
	return s.Storage.InsertAppliedTransaction(ctx, tx)
}
