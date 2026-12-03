package storage

import (
	"bytes"
	"context"
	"fmt"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const MaxTopicOutputPage = 256

// FindTopicOutputsPage reads primary output records, including spent ones, in
// key order. after is the opaque last key returned by the previous page.
// Unreadable records are omitted and counted; store and context errors fail.
func (s *Storage) FindTopicOutputsPage(ctx context.Context, topic string, after []byte, limit int) ([]*engine.Output, []byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	if limit <= 0 || limit > MaxTopicOutputPage {
		return nil, nil, 0, fmt.Errorf("storage: topic page limit must be 1..%d", MaxTopicOutputPage)
	}
	prefix := []byte(prefixOutput + topic + ":")
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	valid := iter.First()
	if len(after) != 0 {
		valid = iter.Seek(after)
		if valid && bytes.Equal(iter.Key(), after) {
			valid = iter.Next()
		}
	}
	outputs := make([]*engine.Output, 0, limit)
	var cursor []byte
	skipped, scanned := 0, 0
	for valid && scanned < limit {
		if err := ctx.Err(); err != nil {
			return nil, nil, skipped, err
		}
		scanned++
		cursor = append(cursor[:0], iter.Key()...)
		record, err := decodeRecord(iter.Value())
		if err != nil {
			skipped++
			valid = iter.Next()
			continue
		}
		output := record.toEngineOutput()
		if err := s.hydrate(output, true); err != nil {
			return nil, nil, skipped, err
		}
		outputs = append(outputs, output)
		valid = iter.Next()
	}
	if err := iter.Error(); err != nil {
		return nil, nil, skipped, fmt.Errorf("storage: iterate topic records: %w", err)
	}
	return outputs, cursor, skipped, nil
}

// HasTopicOutputs checks for one primary output record with a bounded seek.
func (s *Storage) HasTopicOutputs(ctx context.Context, topic string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixOutput+topic+":")), nil)
	found := iter.First()
	err := iter.Error()
	iter.Release()
	if err != nil {
		return false, fmt.Errorf("storage: seek topic record: %w", err)
	}
	return found, nil
}
