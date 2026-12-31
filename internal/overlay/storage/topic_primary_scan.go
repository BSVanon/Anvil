package storage

import (
	"bytes"
	"context"
	"errors"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

type TopicPrimaryOutcome uint8

const (
	TopicPrimaryUnreadable TopicPrimaryOutcome = iota
	TopicPrimaryLive
	TopicPrimarySpent
	TopicPrimaryAbsentBEEF
	TopicPrimaryUnreadableBEEF
	TopicPrimaryReadFailed
)

type TopicPrimary struct {
	Key         string
	Outpoint    *transaction.Outpoint // nil for a noncanonical primary key
	Outcome     TopicPrimaryOutcome
	State       OutputState // independent of BEEF availability
	Transaction *transaction.Transaction
}

// ScanTopicPrimaries visits every primary in key order. A bad row is reported
// to visit. Iterator, context and visitor errors stop the scan.
func (s *Storage) ScanTopicPrimaries(ctx context.Context, topic string, visit func(TopicPrimary) error) error {
	prefix := []byte(prefixOutput + topic + ":")
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	var last *chainhash.Hash
	var tx *transaction.Transaction
	var beefErr error
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := TopicPrimary{Key: string(iter.Key())}
		if op, ok := parseConsumerKey(iter.Key(), prefix); ok && bytes.Equal(iter.Key(), outputKey(topic, op)) {
			row.Outpoint = op
			row.State, _ = decodeOutputState(iter.Value(), topic, op)
			if row.State != OutputUnknown {
				if last == nil || *last != op.Txid {
					last = &op.Txid
					tx, beefErr = s.CompletionTransaction(last)
				}
				row.Transaction = tx
				switch {
				case errors.Is(beefErr, ErrUnreadableCompletionBEEF):
					row.Outcome = TopicPrimaryUnreadableBEEF
				case beefErr != nil:
					row.Outcome = TopicPrimaryReadFailed
				case tx == nil:
					row.Outcome = TopicPrimaryAbsentBEEF
				case row.State == OutputSpent:
					row.Outcome = TopicPrimarySpent
				default:
					row.Outcome = TopicPrimaryLive
				}
			}
		}
		if err := visit(row); err != nil {
			return err
		}
	}
	if err := iter.Error(); err != nil {
		return WrapReadError(err)
	}
	return ctx.Err()
}
