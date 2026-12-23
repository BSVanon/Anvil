package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func (s *Storage) loadVisibleRecord(ctx context.Context, op *transaction.Outpoint, topic *string) (*record, error) {
	if topic != nil || !provenance.IsPublicRequest(ctx) {
		rec, err := s.loadRecord(op, topic)
		if err != nil {
			return nil, err
		}
		hidden, err := s.hiddenFrom(ctx, rec.Topic, op)
		if err != nil {
			return nil, err
		}
		if hidden {
			return nil, engine.ErrNotFound
		}
		return rec, nil
	}

	// A topic-less public read may encounter the same outpoint in more than
	// one topic. Return the first visible record rather than letting a protected
	// topic hide a public copy.
	prefix := txidIndexPrefix(&op.Txid)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		topicName, vout, ok := parseTxidIndexKey(iter.Key(), string(prefix))
		if !ok || vout != op.Index {
			continue
		}
		rec, err := s.loadRecord(op, &topicName)
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			return nil, err
		}
		hidden, err := s.hiddenFrom(ctx, topicName, op)
		if err != nil {
			return nil, err
		}
		if !hidden {
			return rec, nil
		}
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("storage: iterate txi: %w", err)
	}
	return nil, engine.ErrNotFound
}

func (s *Storage) loadRecord(op *transaction.Outpoint, topic *string) (*record, error) {
	if topic != nil {
		body, err := s.db.Get(outputKey(*topic, op), nil)
		if err != nil {
			if errors.Is(err, leveldb.ErrNotFound) {
				return nil, engine.ErrNotFound
			}
			return nil, fmt.Errorf("storage: get record: %w", err)
		}
		return decodeRecord(body)
	}
	prefix := txidIndexPrefix(&op.Txid)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		topicName, vout, ok := parseTxidIndexKey(iter.Key(), string(prefix))
		if !ok || vout != op.Index {
			continue
		}
		body, err := s.db.Get(outputKey(topicName, op), nil)
		if err != nil {
			if errors.Is(err, leveldb.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("storage: get record (any topic): %w", err)
		}
		return decodeRecord(body)
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("storage: iterate txi: %w", err)
	}
	return nil, engine.ErrNotFound
}

func (s *Storage) hydrate(out *engine.Output, includeBEEF bool) error {
	if out == nil {
		return nil
	}
	op := out.Outpoint
	if blob, err := s.db.Get(txConsumedKey(&op.Txid), nil); err == nil {
		out.OutputsConsumed = decodeOutpointBlob(blob)
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return fmt.Errorf("storage: load tx-consumed: %w", err)
	}
	if blob, err := s.db.Get(ancillaryKey(&op.Txid), nil); err == nil {
		out.AncillaryTxids = decodeHashBlob(blob)
	} else if !errors.Is(err, leveldb.ErrNotFound) {
		return fmt.Errorf("storage: load anci: %w", err)
	}
	consumers, err := s.collectConsumers(out.Topic, &op)
	if err != nil {
		return err
	}
	out.ConsumedBy = consumers
	if includeBEEF {
		if blob, err := s.db.Get(beefKey(&op.Txid), nil); err == nil {
			beef, parseErr := normalizedBeefFromBytes(blob, &op.Txid)
			if parseErr != nil {
				s.noteUnreadableBEEF(&op.Txid)
				slog.Warn("storage: output has unparseable or unnormalizable BEEF, skipping from hydration",
					"txid", op.Txid.String(), "vout", op.Index, "error", parseErr)
			} else {
				out.Beef = beef
			}
		} else if !errors.Is(err, leveldb.ErrNotFound) {
			return fmt.Errorf("storage: load beef: %w", err)
		}
	}
	return nil
}

func decodeOutpointBlob(blob []byte) []*transaction.Outpoint {
	if len(blob) == 0 || len(blob)%36 != 0 {
		return nil
	}
	out := make([]*transaction.Outpoint, 0, len(blob)/36)
	for i := 0; i < len(blob); i += 36 {
		if op := transaction.NewOutpointFromBytes(blob[i : i+36]); op != nil {
			out = append(out, op)
		}
	}
	return out
}

func decodeHashBlob(blob []byte) []*chainhash.Hash {
	if len(blob) == 0 || len(blob)%32 != 0 {
		return nil
	}
	out := make([]*chainhash.Hash, 0, len(blob)/32)
	for i := 0; i < len(blob); i += 32 {
		var hash chainhash.Hash
		copy(hash[:], blob[i:i+32])
		out = append(out, &hash)
	}
	return out
}

func (s *Storage) collectConsumers(topic string, op *transaction.Outpoint) ([]*transaction.Outpoint, error) {
	prefix := consumerPrefix(topic, op)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	var out []*transaction.Outpoint
	for iter.Next() {
		if consumer, ok := parseConsumerKey(iter.Key(), prefix); ok {
			out = append(out, consumer)
		}
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("storage: iterate cons: %w", err)
	}
	return out, nil
}

func (s *Storage) clearConsumers(topic string, op *transaction.Outpoint) error {
	prefix := consumerPrefix(topic, op)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	batch := new(leveldb.Batch)
	for iter.Next() {
		batch.Delete(append([]byte(nil), iter.Key()...))
	}
	if err := iter.Error(); err != nil {
		return fmt.Errorf("storage: scan cons for delete: %w", err)
	}
	if batch.Len() == 0 {
		return nil
	}
	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("storage: delete cons: %w", err)
	}
	return nil
}

func hashEqual(a, b *chainhash.Hash) bool {
	if a == nil || b == nil {
		return a == b
	}
	return bytes.Equal(a[:], b[:])
}
