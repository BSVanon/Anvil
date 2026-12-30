package storage

import (
	"errors"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

func (s *Storage) readCompletionKey(key []byte, reads *opt.ReadOptions) (exists, damaged bool, err error) {
	value, err := s.db.Get(key, reads)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, false, nil
	}
	return err == nil, len(value) != 0, err
}

func stagePrimaryRepair(batch *leveldb.Batch, key []byte, pair OwedPair, class string, entries *[]Abandonment) {
	batch.Put(key, nil)
	*entries = append(*entries, Abandonment{OwedPair: pair, ErrorClass: class})
}

// RepairOwedPrimaryKeys uses a surviving debt as evidence for the fence and
// its live output records as evidence for transaction index entries.
func (s *Storage) RepairOwedPrimaryKeys(pair OwedPair, record *OwedRecord) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	owed, err := s.HasOwed(pair.Topic, &pair.Txid)
	if err != nil || !owed {
		return err
	}
	batch := new(leveldb.Batch)
	var entries []Abandonment
	check := func(key []byte, class string) error {
		exists, damaged, err := s.readCompletionKey(key, nil)
		if err == nil && (!exists || damaged) {
			stagePrimaryRepair(batch, key, pair, class, &entries)
		}
		return err
	}
	if err := check(appliedKey(pair.Topic, &pair.Txid), AbandonmentDamagedFence); err != nil {
		return err
	}
	for _, vout := range record.Vouts {
		point := &transaction.Outpoint{Txid: pair.Txid, Index: vout}
		key := txidIndexKey(&pair.Txid, pair.Topic, vout)
		exists, damaged, err := s.readCompletionKey(key, nil)
		if err != nil {
			return err
		}
		if !exists || damaged {
			present, err := s.db.Has(outputKey(pair.Topic, point), nil)
			if err != nil {
				return err
			}
			if present {
				stagePrimaryRepair(batch, key, pair, AbandonmentDamagedIndex, &entries)
			}
		}
	}
	if batch.Len() == 0 {
		return nil
	}
	if err := s.stageAbandonments(batch, entries); err != nil {
		return err
	}
	return s.db.Write(batch, &opt.WriteOptions{Sync: true})
}
