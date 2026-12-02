package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// UpdateTransactionBEEF overwrites the BEEF blob and its fixed-size node
// metadata in one batch.
func (s *Storage) UpdateTransactionBEEF(ctx context.Context, txid *chainhash.Hash, beef *transaction.Beef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if txid == nil {
		return errors.New("storage: nil txid")
	}
	batch := new(leveldb.Batch)
	if beef == nil {
		batch.Delete(beefKey(txid))
		batch.Delete(gaspNodeSizeKey(txid))
	} else {
		body, err := storableBeefBytes(beef)
		if err != nil {
			return fmt.Errorf("storage: serialise beef: %w", err)
		}
		batch.Put(beefKey(txid), body)
		putGASPNodeSizes(batch, beef)
	}
	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("storage: write beef and node size: %w", err)
	}
	return nil
}
