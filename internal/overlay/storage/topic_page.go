package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const MaxTopicOutputPage = 256

// FindTopicOutputsPage reads primary output records, including spent ones, in
// key order. after is the opaque last key examined by the previous page.
// The limit counts visible outputs, with at most MaxTopicOutputPage records scanned.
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
	check, release, err := s.OpenTopicOutputFilter(ctx, topic)
	defer release()
	if err != nil || check == nil {
		return nil, nil, 0, err
	}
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
	for valid && scanned < MaxTopicOutputPage && len(outputs) < limit {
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
		if record.Topic != topic || record.TxidHex != output.Outpoint.Txid.String() ||
			!bytes.Equal(iter.Key(), outputKey(topic, &output.Outpoint)) {
			skipped++
			valid = iter.Next()
			continue
		}
		visible, err := check(&output.Outpoint)
		if err != nil {
			return nil, nil, skipped, err
		}
		if !visible {
			valid = iter.Next()
			continue
		}
		blob, err := s.db.Get(beefKey(&output.Outpoint.Txid), nil)
		if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
			return nil, nil, skipped, err
		}
		if err == nil {
			// The source counts absent or unreadable subjects without logging
			// their outpoints or the decoder's error.
			output.Beef, err = normalizedBeefFromBytes(blob, &output.Outpoint.Txid)
			if err != nil {
				s.noteUnreadableBEEF(&output.Outpoint.Txid)
			}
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
