package storage

import (
	"errors"
	"slices"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// UnappliedPair holds the tx index entries for one pair with no applied fence.
type UnappliedPair struct {
	OwedPair
	Vouts []uint32
}

// ScanUnappliedPairs streams unfenced pairs from a keys-only pass. Only entries
// for the current transaction are retained, including topics containing colons.
func (s *Storage) ScanUnappliedPairs(visit func(UnappliedPair)) (scanned int, err error) {
	reads := &opt.ReadOptions{DontFillCache: true}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixTxidIndex)), reads)
	defer iter.Release()
	const prefixLen = len(prefixTxidIndex) + chainhash.HashSize*2 + 1
	var txPrefix string
	var txid *chainhash.Hash
	topics := make(map[string]*UnappliedPair)
	flush := func() {
		for _, pair := range topics {
			if pair != nil {
				visit(*pair)
			}
		}
		clear(topics)
	}
	for iter.Next() {
		key := iter.Key()
		if len(key) <= prefixLen || key[prefixLen-1] != ':' {
			continue
		}
		if string(key[:prefixLen]) != txPrefix {
			flush()
			txPrefix = string(key[:prefixLen])
			txid, _ = chainhash.NewHashFromHex(txPrefix[len(prefixTxidIndex) : prefixLen-1])
		}
		topic, vout, ok := parseTxidIndexKey(key, txPrefix)
		if !ok || txid == nil {
			continue
		}
		pair, seen := topics[topic]
		if !seen {
			applied, damaged, err := s.readCompletionKey(appliedKey(topic, txid), reads)
			scanned++
			// Staging retries a failed fence read and can isolate it to this topic.
			if err != nil || !applied || damaged {
				pair = &UnappliedPair{OwedPair: OwedPair{Topic: topic, Txid: *txid}}
			}
			topics[topic] = pair
		}
		if pair == nil && len(iter.Value()) != 0 {
			pair = &UnappliedPair{OwedPair: OwedPair{Topic: topic, Txid: *txid}}
			topics[topic] = pair
		}
		if pair != nil {
			pair.Vouts = append(pair.Vouts, vout)
		}
	}
	if err := iter.Error(); err != nil {
		return scanned, err
	}
	flush()
	return scanned, nil
}

// StageUnappliedPair installs a fence and any corresponding debt together.
func (s *Storage) StageUnappliedPair(candidate UnappliedPair) (bool, error) {
	staged, err := s.StageUnappliedPairs([]UnappliedPair{candidate})
	return staged != 0, err
}

// StageUnappliedPairs syncs one bounded group. An orphan gets a fence alone.
func (s *Storage) StageUnappliedPairs(candidates []UnappliedPair) (int, error) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	c := &s.completion
	c.mu.Lock()
	var waiting []string
	if c.waitTopics != nil {
		waiting = c.waitTopics()
	}
	c.mu.Unlock()
	batch := new(leveldb.Batch)
	var staged int
	var abandonments []Abandonment
	for _, candidate := range candidates {
		// Leave any existing debt and its fence intact until its lookup runs.
		if slices.Contains(waiting, candidate.Topic) {
			owed, err := s.HasOwed(candidate.Topic, &candidate.Txid)
			if err != nil {
				return 0, err
			}
			if owed {
				continue
			}
		}
		ok, err := s.stageUnappliedPair(batch, candidate, &abandonments)
		if err != nil {
			return 0, err
		}
		if ok {
			staged++
		}
	}
	if batch.Len() == 0 {
		return 0, nil
	}
	if err := s.stageAbandonments(batch, abandonments); err != nil {
		return 0, err
	}
	// Boot holds claims false until the durable debt has been counted.
	if err := s.db.Write(batch, &opt.WriteOptions{Sync: true}); err != nil {
		return 0, err
	}
	return staged, nil
}

func (s *Storage) stageUnappliedPair(batch *leveldb.Batch, candidate UnappliedPair, abandonments *[]Abandonment) (bool, error) {
	pair := candidate.OwedPair
	fence := appliedKey(pair.Topic, &pair.Txid)
	applied, damagedFence, err := s.readCompletionKey(fence, nil)
	if err != nil {
		return false, err
	}
	for _, vout := range candidate.Vouts {
		key := txidIndexKey(&pair.Txid, pair.Topic, vout)
		_, damaged, err := s.readCompletionKey(key, nil)
		if err != nil {
			return false, err
		}
		if damaged {
			stagePrimaryRepair(batch, key, pair, AbandonmentDamagedIndex, abandonments)
		}
	}
	if damagedFence {
		stagePrimaryRepair(batch, fence, pair, AbandonmentDamagedFence, abandonments)
	}
	if applied {
		return false, nil
	}
	existing, err := s.ReadOwed(pair)
	if err != nil {
		return false, err
	}
	if existing != nil {
		stagePrimaryRepair(batch, fence, pair, AbandonmentDamagedFence, abandonments)
		return true, nil
	}
	batch.Put(fence, nil)
	record := OwedRecord{Vouts: []uint32{}, Parents: []*transaction.Outpoint{}, BootSweep: true}
	for _, vout := range candidate.Vouts {
		point := &transaction.Outpoint{Txid: pair.Txid, Index: vout}
		present, err := s.db.Has(outputKey(pair.Topic, point), nil)
		if err != nil {
			return false, err
		}
		if present {
			record.Vouts = append(record.Vouts, vout)
		}
	}
	if len(record.Vouts) == 0 {
		return false, nil
	}
	damaged, err := s.sweepParents(pair, &record)
	if err != nil {
		return false, err
	}
	if damaged < 0 {
		// The list cannot identify individual links. The fence makes the
		// unreadable list terminal for this sweep without blocking the child.
		*abandonments = append(*abandonments, Abandonment{OwedPair: pair, ErrorClass: AbandonmentDamagedConsumed})
	} else {
		for range damaged {
			*abandonments = append(*abandonments, Abandonment{OwedPair: pair, ErrorClass: AbandonmentDamagedParent})
		}
	}
	body, err := marshalOwedRecord(record)
	if err != nil {
		return false, err
	}
	batch.Put(owedKey(pair.Topic, &pair.Txid), body)
	return true, nil
}

func (s *Storage) sweepParents(pair OwedPair, record *OwedRecord) (int, error) {
	blob, err := s.db.Get(txConsumedKey(&pair.Txid), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(blob)%36 != 0 {
		return -1, nil
	}
	damaged := make(map[transaction.Outpoint]struct{})
	for _, parent := range decodeOutpointBlob(blob) {
		present, spent, spender, err := s.CompletionOutput(pair.Topic, parent)
		if IsDamagedCompletionOutput(err) {
			damaged[*parent] = struct{}{}
			continue
		}
		if err != nil {
			return 0, err
		}
		if present && spent && (spender == nil || *spender == pair.Txid) {
			record.Parents = append(record.Parents, parent)
		}
	}
	return len(damaged), nil
}

// HasStoredTransaction checks for a primary record without hydrating outputs.
func (s *Storage) HasStoredTransaction(topic string, txid *chainhash.Hash) (bool, error) {
	prefix := txidIndexPrefix(txid)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		manager, vout, ok := parseTxidIndexKey(iter.Key(), string(prefix))
		if ok && topic == manager {
			present, err := s.db.Has(outputKey(topic, &transaction.Outpoint{Txid: *txid, Index: vout}), nil)
			if present || err != nil {
				return present, err
			}
		}
	}
	return false, iter.Error()
}

// HasBootDebt is the rebuild guard before public claim counters are loaded.
func (s *Storage) HasBootDebt(topic string) (bool, error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(owedPrefix+topic+":")), nil)
	defer iter.Release()
	for iter.Next() {
		pair, ok := parseOwedKey(iter.Key())
		if ok && pair.Topic == topic {
			return true, nil
		}
	}
	return false, iter.Error()
}
