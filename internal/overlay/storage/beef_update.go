package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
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
	s.insertMu.Lock()
	defer s.insertMu.Unlock()

	var body []byte
	if beef != nil {
		var err error
		body, err = StorableBEEFBytes(beef, txid)
		if err != nil {
			return fmt.Errorf("storage: serialise beef: %w", err)
		}
	}
	oldBody, err := s.db.Get(beefKey(txid), nil)
	if err != nil && !errors.Is(err, leveldb.ErrNotFound) {
		return fmt.Errorf("storage: read existing beef: %w", err)
	}
	beefChanged := (beef == nil) != errors.Is(err, leveldb.ErrNotFound) || !bytes.Equal(body, oldBody)
	if !beefChanged {
		referenced, err := s.transactionReferenced(txid)
		if err != nil {
			return err
		}
		if !referenced {
			return nil
		}
		// The BEEF and every charge derived from it were handled by the first
		// update. Merkle proof handling can call this once per output.
		return nil
	}

	batch := new(sequenceBatch)
	topics, referenced, unreadable, err := s.rechargeTransactionRecords(ctx, batch, txid, uint64(len(body)), uint64(len(oldBody)))
	if err != nil {
		return err
	}
	if !referenced {
		return nil
	}
	if beef == nil {
		batch.Delete(beefKey(txid))
		batch.Delete(gaspNodeSizeKey(txid))
	} else {
		batch.Put(beefKey(txid), body)
		putGASPNodeSizes(&batch.Batch, beef)
	}
	if err := s.writeSequenceBatch(batch); err != nil {
		return fmt.Errorf("storage: write beef and node size: %w", err)
	}
	if unreadable > 0 {
		slog.Warn("storage skipped unreadable output records while recharging BEEF", "records", unreadable)
	}
	for _, topic := range topics {
		s.notifyTopicSize(topic)
	}
	return nil
}

func (s *Storage) transactionReferenced(txid *chainhash.Hash) (bool, error) {
	iter := s.db.NewIterator(util.BytesPrefix(txidIndexPrefix(txid)), nil)
	referenced := iter.Next()
	err := iter.Error()
	iter.Release()
	if err != nil {
		return false, fmt.Errorf("storage: scan transaction outputs: %w", err)
	}
	return referenced, nil
}

type chargedRecord struct {
	key []byte
	rec *record
}

// rechargeTransactionRecords updates every output's persisted share so the
// records in each topic sum to the BEEF bytes stored for the transaction.
func (s *Storage) rechargeTransactionRecords(ctx context.Context, batch *sequenceBatch, txid *chainhash.Hash, beefBytes, oldBeefBytes uint64) ([]string, bool, int, error) {
	byTopic := make(map[string][]*transaction.Outpoint)
	prefix := txidIndexPrefix(txid)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, false, 0, err
		}
		topic, vout, ok := parseTxidIndexKey(iter.Key(), string(prefix))
		if !ok {
			continue
		}
		byTopic[topic] = append(byTopic[topic], &transaction.Outpoint{Txid: *txid, Index: vout})
	}
	if err := iter.Error(); err != nil {
		return nil, false, 0, fmt.Errorf("storage: scan transaction outputs: %w", err)
	}
	referenced := len(byTopic) > 0
	topics := make([]string, 0, len(byTopic))
	unreadable := 0
	for topic, outpoints := range byTopic {
		if err := s.bumpTopicSequence(batch, topic); err != nil {
			return nil, referenced, unreadable, err
		}
		if _, counted, err := s.TopicStoredSize(topic); err != nil {
			return nil, referenced, unreadable, err
		} else if !counted {
			continue
		}
		records := make([]chargedRecord, 0, len(outpoints))
		topicUnreadable := 0
		for _, op := range outpoints {
			key := outputKey(topic, op)
			body, err := s.db.Get(key, nil)
			if errors.Is(err, leveldb.ErrNotFound) {
				unreadable++
				topicUnreadable++
				continue
			}
			if err != nil {
				return nil, referenced, unreadable, fmt.Errorf("storage: read recharged record: %w", err)
			}
			rec, err := decodeRecord(body)
			if err != nil {
				unreadable++
				topicUnreadable++
				continue
			}
			if rec.Topic != topic {
				continue
			}
			records = append(records, chargedRecord{key: key, rec: rec})
		}
		if len(records) == 0 {
			if topicUnreadable > 0 {
				size, err := s.recountTopicSize(topic, nil)
				if err != nil {
					return nil, referenced, unreadable, err
				}
				putTopicSize(&batch.Batch, topic, size)
				topics = append(topics, topic)
			}
			continue
		}
		var oldBytes uint64
		legacy := 0
		for _, item := range records {
			if item.rec.Bytes == nil {
				legacy++
				continue
			}
			oldBytes += *item.rec.Bytes
		}
		if legacy > 0 {
			share := (oldBeefBytes + uint64(legacy) - 1) / uint64(legacy)
			oldBytes += share * uint64(legacy)
		}
		share, remainder := beefBytes/uint64(len(records)), beefBytes%uint64(len(records))
		replacements := make(map[string]*record, len(records))
		for i, item := range records {
			charge := share
			if uint64(i) < remainder {
				charge++
			}
			replacements[string(item.key)] = item.rec
			if item.rec.Bytes != nil && *item.rec.Bytes == charge {
				continue
			}
			item.rec.Bytes = &charge
			body, err := encodeRecord(item.rec)
			if err != nil {
				return nil, referenced, unreadable, fmt.Errorf("storage: encode recharged record: %w", err)
			}
			batch.Put(item.key, body)
		}
		if topicUnreadable > 0 {
			size, err := s.recountTopicSize(topic, replacements)
			if err != nil {
				return nil, referenced, unreadable, err
			}
			putTopicSize(&batch.Batch, topic, size)
			topics = append(topics, topic)
			continue
		}
		delta, err := chargedBytesDelta(beefBytes, oldBytes)
		if err != nil {
			return nil, referenced, unreadable, err
		}
		if err := s.addTopicSize(&batch.Batch, topic, 0, delta, 0); err != nil {
			return nil, referenced, unreadable, err
		}
		if delta != 0 {
			topics = append(topics, topic)
		}
	}
	return topics, referenced, unreadable, nil
}

// recountTopicSize is the rare corrupt-record path. It mirrors the rebuild's
// skip policy while reading pending replacements from memory, so the counter
// committed with the proof upgrade already matches the next rebuild.
func (s *Storage) recountTopicSize(topic string, replacements map[string]*record) (TopicSize, error) {
	var size TopicSize
	legacy := make(map[string]uint64)
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixOutput+topic+":")), nil)
	defer iter.Release()
	for iter.Next() {
		rec := replacements[string(iter.Key())]
		if rec == nil {
			var err error
			rec, err = decodeRecord(iter.Value())
			if err != nil {
				continue
			}
		}
		if rec.Topic != topic {
			continue
		}
		size.Outputs++
		size.Overhead += rec.overhead()
		if rec.Bytes != nil {
			size.Bytes += *rec.Bytes
		} else {
			legacy[rec.TxidHex]++
		}
	}
	if err := iter.Error(); err != nil {
		return TopicSize{}, fmt.Errorf("storage: recount topic after unreadable record: %w", err)
	}
	for txidHex, count := range legacy {
		beefBytes, err := s.recordCharge(&record{TxidHex: txidHex})
		if err != nil {
			return TopicSize{}, err
		}
		size.Bytes += ((beefBytes + count - 1) / count) * count
	}
	return size, nil
}

func chargedBytesDelta(newBytes, oldBytes uint64) (int64, error) {
	if newBytes >= oldBytes {
		if newBytes-oldBytes > math.MaxInt64 {
			return 0, errors.New("storage: BEEF charge delta overflows int64")
		}
		return int64(newBytes - oldBytes), nil
	}
	if oldBytes-newBytes > math.MaxInt64 {
		return 0, errors.New("storage: BEEF charge delta overflows int64")
	}
	return -int64(oldBytes - newBytes), nil
}
