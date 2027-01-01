package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// StoredOutputAdmissionTime returns the score assigned by InsertOutputs. It
// deliberately bypasses requester visibility because declared indexing runs
// only after that output has been committed for the same topic.
func (s *Storage) StoredOutputAdmissionTime(ctx context.Context, topic string, outpoint *transaction.Outpoint) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if outpoint == nil {
		return 0, errors.New("storage: nil outpoint")
	}
	rec, err := s.loadRecord(outpoint, &topic)
	if err != nil {
		return 0, err
	}
	return int64(rec.Score), nil
}

// FindOutput returns the record for one outpoint, optionally hydrated with
// BEEF, OutputsConsumed and ConsumedBy. A nil topic finds the topic through the
// txid index. Under a public requester marker a protected output answers
// exactly as one the node doesn't hold.
func (s *Storage) FindOutput(ctx context.Context, outpoint *transaction.Outpoint, topic *string, spent *bool, includeBEEF bool) (*engine.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if outpoint == nil {
		return nil, errors.New("storage: nil outpoint")
	}
	rec, err := s.loadVisibleRecord(ctx, outpoint, topic)
	if err != nil {
		return nil, err
	}
	if spent != nil && rec.Spent != *spent {
		return nil, engine.ErrNotFound
	}
	out := rec.toEngineOutput()
	if err := s.hydrate(out, includeBEEF); err != nil {
		return nil, err
	}
	return out, nil
}

// FindOutputs is the batch form of FindOutput. The result is positionally
// parallel to outpoints: out[i] answers outpoints[i], and is nil where nothing
// matched or outpoints[i] is nil. Upstream mergeExistingOutputs uses the index
// as the input vin, so compacting the misses would renumber sparse spends.
func (s *Storage) FindOutputs(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spent *bool, includeBEEF bool) ([]*engine.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var topicPtr *string
	if topic != "" {
		topicPtr = &topic
	}
	out := make([]*engine.Output, len(outpoints))
	for i, op := range outpoints {
		if op == nil {
			continue
		}
		rec, err := s.loadVisibleRecord(ctx, op, topicPtr)
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if spent != nil && rec.Spent != *spent {
			continue
		}
		item := rec.toEngineOutput()
		if err := s.hydrate(item, includeBEEF); err != nil {
			return nil, err
		}
		out[i] = item
	}
	return out, nil
}

// FindOutputsForTransaction returns every (topic, vout) record indexed under a
// txid, from the txi3 index.
func (s *Storage) FindOutputsForTransaction(ctx context.Context, txid *chainhash.Hash, includeBEEF bool) ([]*engine.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if txid == nil {
		return nil, errors.New("storage: nil txid")
	}
	prefix := txidIndexPrefix(txid)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	var out []*engine.Output
	for iter.Next() {
		topic, vout, ok := parseTxidIndexKey(iter.Key(), string(prefix))
		if !ok {
			continue
		}
		op := &transaction.Outpoint{Txid: *txid, Index: vout}
		rec, err := s.loadRecord(op, &topic)
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			return nil, err
		}
		hidden, err := s.hiddenFrom(ctx, topic, op)
		if err != nil {
			return nil, err
		}
		if hidden {
			continue
		}
		item := rec.toEngineOutput()
		if err := s.hydrate(item, includeBEEF); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("storage: iterate txi: %w", err)
	}
	return out, nil
}

// FindUTXOsForTopic returns a topic's unspent outputs with score >= since, up
// to limit (0 = unbounded), in score order. A public request on an active node
// pages the public score index, so since and limit apply to public outputs only.
func (s *Storage) FindUTXOsForTopic(ctx context.Context, topic string, since float64, limit uint32, includeBEEF bool) ([]*engine.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !provenance.IsPublicRequest(ctx) {
		return s.findUTXOsInScoreIndex(ctx, topic, since, limit, includeBEEF, false, false)
	}
	active, hasProtected := s.publicListingMode(topic)
	if active {
		return s.findUTXOsInScoreIndex(ctx, topic, since, limit, includeBEEF, true, false)
	}
	// The common open-node path is byte-for-byte the old index scan and does
	// not touch a provenance key.
	return s.findUTXOsInScoreIndex(ctx, topic, since, limit, includeBEEF, false, hasProtected)
}

func (s *Storage) findUTXOsInScoreIndex(ctx context.Context, topic string, since float64, limit uint32, includeBEEF, publicIndex, filterProtected bool) ([]*engine.Output, error) {
	lo, hi := topicIndexLowerBound(topic, since), topicIndexUpperBound(topic)
	if publicIndex {
		lo, hi = publicScoreLowerBound(topic, since), publicScoreUpperBound(topic)
	}
	if after, _ := ctx.Value(scoreAfterKey{}).(*transaction.Outpoint); after != nil {
		key := topicIndexKey(topic, since, after)
		if publicIndex {
			key = publicScoreKey(topic, since, after)
		}
		lo = keyAfter(key)
	}
	iter := s.db.NewIterator(&util.Range{Start: lo, Limit: hi}, nil)
	defer iter.Release()
	check, release, err := s.OpenTopicOutputFilter(ctx, topic)
	defer release()
	if err != nil || check == nil {
		return nil, err
	}
	out := make([]*engine.Output, 0)
	for iter.Next() {
		if limit > 0 && uint32(len(out)) >= limit {
			break
		}
		txidHex, vout, ok := parseTopicIndexKey(iter.Key())
		if publicIndex {
			txidHex, vout, ok = parsePublicScoreKey(iter.Key())
		}
		if !ok {
			continue
		}
		op, err := outpointFromHex(txidHex, vout)
		if err != nil {
			continue
		}
		visible, err := check(op)
		if err != nil {
			return nil, err
		}
		if !visible {
			continue
		}
		if filterProtected {
			protected, err := s.IsOutputProtected(topic, op)
			if err != nil {
				return nil, fmt.Errorf("storage: check protected output: %w", err)
			}
			if protected {
				continue
			}
		}
		rec, err := s.loadRecord(op, &topic)
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if rec.Spent {
			continue
		}
		item := rec.toEngineOutput()
		if err := s.hydrate(item, includeBEEF); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("storage: iterate score index: %w", err)
	}
	return out, nil
}
