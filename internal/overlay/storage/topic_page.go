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
func (s *Storage) FindTopicOutputsPage(ctx context.Context, topic string, after []byte, limit int) ([]*engine.Output, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if limit <= 0 || limit > MaxTopicOutputPage {
		return nil, nil, fmt.Errorf("storage: topic page limit must be 1..%d", MaxTopicOutputPage)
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
	for valid && len(outputs) < limit {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		record, err := decodeRecord(iter.Value())
		if err != nil {
			return nil, nil, fmt.Errorf("storage: decode topic record: %w", err)
		}
		output := record.toEngineOutput()
		if err := s.hydrate(output, true); err != nil {
			return nil, nil, err
		}
		outputs = append(outputs, output)
		cursor = append(cursor[:0], iter.Key()...)
		valid = iter.Next()
	}
	if err := iter.Error(); err != nil {
		return nil, nil, fmt.Errorf("storage: iterate topic records: %w", err)
	}
	return outputs, cursor, nil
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
