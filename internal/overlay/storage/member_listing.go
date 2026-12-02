package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// FindMemberUTXOsForTopic scans the ordinary score index from (since, after),
// excluding after. It is used only by the authenticated member sync route.
func (s *Storage) FindMemberUTXOsForTopic(ctx context.Context, topic string, since float64, after *transaction.Outpoint, limit uint32, includeBEEF bool) ([]*engine.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lo := topicIndexLowerBound(topic, since)
	if after != nil {
		lo = keyAfter(topicIndexKey(topic, since, after))
	}
	iter := s.db.NewIterator(&util.Range{Start: lo, Limit: topicIndexUpperBound(topic)}, nil)
	defer iter.Release()
	out := make([]*engine.Output, 0)
	for iter.Next() {
		if limit > 0 && uint32(len(out)) >= limit {
			break
		}
		txidHex, vout, ok := parseTopicIndexKey(iter.Key())
		if !ok {
			continue
		}
		op, err := outpointFromHex(txidHex, vout)
		if err != nil {
			continue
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
		return nil, fmt.Errorf("storage: iterate member score index: %w", err)
	}
	return out, nil
}
