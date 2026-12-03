package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	gaspNodeSizeRecordBytes         = 16
	nodeSizeBackfillRecordsPerBatch = 4096
)

// ErrGASPNodePermanentlyUnavailable means the size backfill completed without
// producing metadata for the requested transaction, so its stored BEEF cannot
// be served. The error also wraps leveldb.ErrNotFound for compatibility.
var ErrGASPNodePermanentlyUnavailable = errors.New("storage: GASP node permanently unavailable")

func encodedGASPNodeSize(tx *transaction.Transaction) [gaspNodeSizeRecordBytes]byte {
	proofBytes := 0
	if tx.MerklePath != nil {
		proofBytes = len(tx.MerklePath.Bytes())
	}
	var encoded [gaspNodeSizeRecordBytes]byte
	binary.BigEndian.PutUint64(encoded[:8], uint64(len(tx.Bytes())))
	binary.BigEndian.PutUint64(encoded[8:], uint64(proofBytes))
	return encoded
}

// putGASPNodeSizes stores the raw transaction and proof byte lengths for every
// materialized transaction in beef. The member handler reads this fixed-size
// record before hydrating BEEF or constructing transaction/proof hex strings.
func putGASPNodeSizes(batch *leveldb.Batch, beef *transaction.Beef) {
	if batch == nil || beef == nil {
		return
	}
	for txid, beefTx := range beef.Transactions {
		if beefTx == nil || beefTx.Transaction == nil {
			continue
		}
		encoded := encodedGASPNodeSize(beefTx.Transaction)
		hash := txid
		batch.Put(gaspNodeSizeKey(&hash), encoded[:])
	}
}

// BackfillGASPNodeSizes builds fixed-size metadata for BEEF stored before the
// size family existed. It writes bounded idempotent batches and records its done
// marker only after the complete scan, so an interruption safely repeats it.
// Unreadable BEEF values are omitted from the metadata and returned as skipped.
func (s *Storage) BackfillGASPNodeSizes(ctx context.Context, progress func(processed int)) (skipped int, err error) {
	done, err := s.db.Has(gaspNodeSizeBackfillDoneKey, nil)
	if err != nil {
		return 0, fmt.Errorf("storage: check GASP node-size backfill marker: %w", err)
	}
	if done {
		return 0, nil
	}
	batchLimit := s.nodeSizeBackfillRecordsPerBatch
	if batchLimit <= 0 {
		batchLimit = nodeSizeBackfillRecordsPerBatch
	}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixBEEF)), nil)
	defer iter.Release()
	batch := new(leveldb.Batch)
	processed, inBatch := 0, 0
	writeBatch := func() error {
		if batch.Len() > 0 {
			if err := s.db.Write(batch, nil); err != nil {
				return fmt.Errorf("storage: write GASP node-size backfill: %w", err)
			}
			batch.Reset()
		}
		if s.nodeSizeBackfillBatchHook != nil {
			return s.nodeSizeBackfillBatchHook(processed)
		}
		return nil
	}
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return skipped, err
		}
		processed++
		if progress != nil && processed%10_000 == 0 {
			progress(processed)
		}
		beef, err := safeNewBeefFromBytes(iter.Value())
		if err != nil {
			skipped++
			continue
		}
		for txid, beefTx := range beef.Transactions {
			if beefTx == nil || beefTx.Transaction == nil {
				continue
			}
			hash := txid
			exists, err := s.db.Has(gaspNodeSizeKey(&hash), nil)
			if err != nil {
				return skipped, fmt.Errorf("storage: check GASP node-size record: %w", err)
			}
			if !exists {
				encoded := encodedGASPNodeSize(beefTx.Transaction)
				batch.Put(gaspNodeSizeKey(&hash), encoded[:])
			}
		}
		inBatch++
		if inBatch == batchLimit {
			if err := writeBatch(); err != nil {
				return skipped, err
			}
			inBatch = 0
		}
	}
	if err := iter.Error(); err != nil {
		return skipped, fmt.Errorf("storage: iterate BEEF during GASP node-size backfill: %w", err)
	}
	if inBatch > 0 {
		if err := writeBatch(); err != nil {
			return skipped, err
		}
	}
	if err := s.db.Put(gaspNodeSizeBackfillDoneKey, []byte{1}, nil); err != nil {
		return skipped, fmt.Errorf("storage: write GASP node-size backfill marker: %w", err)
	}
	return skipped, nil
}

// GASPNodeSize returns fixed-size metadata only; it never reads or parses the
// stored BEEF value.
func (s *Storage) GASPNodeSize(ctx context.Context, txid *chainhash.Hash) (rawTxBytes, proofBytes int64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if txid == nil {
		return 0, 0, errors.New("storage: nil GASP node txid")
	}
	encoded, err := s.db.Get(gaspNodeSizeKey(txid), nil)
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			done, markerErr := s.db.Has(gaspNodeSizeBackfillDoneKey, nil)
			if markerErr != nil {
				return 0, 0, fmt.Errorf("storage: check GASP node-size backfill marker: %w", markerErr)
			}
			if done {
				return 0, 0, errors.Join(ErrGASPNodePermanentlyUnavailable, leveldb.ErrNotFound)
			}
			return 0, 0, leveldb.ErrNotFound
		}
		return 0, 0, fmt.Errorf("storage: read GASP node size: %w", err)
	}
	if len(encoded) != gaspNodeSizeRecordBytes {
		return 0, 0, errors.New("storage: invalid GASP node size record")
	}
	raw := binary.BigEndian.Uint64(encoded[:8])
	proof := binary.BigEndian.Uint64(encoded[8:])
	if raw > uint64(^uint64(0)>>1) || proof > uint64(^uint64(0)>>1) {
		return 0, 0, errors.New("storage: GASP node size overflows int64")
	}
	return int64(raw), int64(proof), nil
}
