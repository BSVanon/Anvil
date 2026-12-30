package storage

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"math"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

var errDamagedBookkeeping = errors.New("storage: damaged abandonment bookkeeping")

// RepairAbandonmentBookkeeping checks the bounded history and its derived
// counters at boot and on operator repair. Ordinary count reads stay indexed.
func (s *Storage) RepairAbandonmentBookkeeping() error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	return s.rebuildAbandonmentCounts()
}

func (s *Storage) rebuildAbandonmentCounts() error {
	var batch leveldb.Batch
	skipped, err := s.reconcileAbandonmentBookkeeping(&batch, nil, 0)
	if err != nil {
		return err
	}
	if batch.Len() == 0 {
		return nil
	}
	if err := s.db.Write(&batch, &opt.WriteOptions{Sync: true}); err != nil {
		return err
	}
	if skipped > 0 {
		slog.Warn("overlay abandonment backfill skipped unreadable entries", "error_class", "invalid_abandonment", "count", skipped)
	}
	return nil
}

func (s *Storage) reconcileAbandonmentBookkeeping(batch *leveldb.Batch, entries []Abandonment, extraSkipped uint64) (uint64, error) {
	var resets []Abandonment
	reset := func(topic string) {
		resets = append(resets, Abandonment{OwedPair: OwedPair{Topic: topic}, ErrorClass: AbandonmentBookkeepingReset})
	}
	retained := []Abandonment{}
	counts := make(map[string]uint64)
	var cursor, skipped uint64
	iter := s.db.NewIterator(util.BytesPrefix([]byte(abandonmentListPrefix)), nil)
	for iter.Next() {
		entry, err := decodeAbandonment(iter.Key(), iter.Value())
		if err != nil {
			batch.Delete(iter.Key())
			skipped++
			continue
		}
		retained = append(retained, entry)
		cursor = entry.sequence
		if entry.Topic != "" {
			counts[entry.Topic]++
		}
	}
	iterErr := iter.Error()
	iter.Release()
	if iterErr != nil {
		return 0, iterErr
	}

	staged := make(map[string]uint64)
	put := func(key string, value uint64) {
		staged[key] = value
		batch.Put([]byte(key), binary.BigEndian.AppendUint64(nil, value))
	}
	current, exists, err := s.readAbandonmentCounter(abandonmentSequence)
	switch {
	case errors.Is(err, errDamagedBookkeeping), err == nil && (!exists && cursor > 0 || current < cursor):
		// Allocate above surviving history so a recycled sequence cannot
		// replace a retained entry or an operator's in-flight snapshot.
		put(abandonmentSequence, cursor)
		reset("")
	case err != nil:
		return 0, err
	}

	for _, key := range []string{abandonmentSkipped, legacyWithoutBEEFCounter} {
		value, _, err := s.readAbandonmentCounter(key)
		switch {
		case errors.Is(err, errDamagedBookkeeping):
			put(key, 0)
			reset("")
		case err != nil:
			return 0, err
		}
		if key == abandonmentSkipped && skipped+extraSkipped != 0 {
			put(key, value+skipped+extraSkipped)
		}
	}

	for _, prefix := range []string{abandonmentActiveTopicPrefix, abandonmentTopicPrefix} {
		seen := make(map[string]bool)
		iter := s.db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
		for iter.Next() {
			key := string(iter.Key())
			topic := key[len(prefix):]
			seen[topic] = true
			prior, err := decodeAbandonmentCounter(iter.Value())
			if prefix == abandonmentActiveTopicPrefix {
				switch {
				case counts[topic] == 0:
					batch.Delete(iter.Key())
					staged[key] = 0
				case err != nil || prior != counts[topic]:
					put(key, counts[topic])
				}
			} else if err != nil {
				put(key, 0)
				reset(topic)
			}
		}
		iterErr := iter.Error()
		iter.Release()
		if iterErr != nil {
			return 0, iterErr
		}
		for topic, count := range counts {
			if seen[topic] {
				continue
			}
			if prefix == abandonmentActiveTopicPrefix {
				put(prefix+topic, count)
			} else {
				put(prefix+topic, 0)
				reset(topic)
			}
		}
	}
	total, exists, err := s.readAbandonmentCounter(abandonmentActive)
	if err != nil && !errors.Is(err, errDamagedBookkeeping) {
		return 0, err
	}
	if err != nil || !exists || total != uint64(len(retained)) {
		put(abandonmentActive, uint64(len(retained)))
	}
	if ready, err := s.abandonmentCountsReady(); err != nil {
		return 0, err
	} else if !ready {
		batch.Put([]byte(abandonmentActiveReady), []byte{abandonmentCountsVersion})
	}
	counter := func(key string) (uint64, error) {
		if value, ok := staged[key]; ok {
			return value, nil
		}
		return s.abandonmentCounter(key)
	}
	return skipped, s.appendAbandonments(batch, append(resets, entries...), counter, retained)
}

func (s *Storage) readAbandonmentCounter(key string) (uint64, bool, error) {
	body, err := s.db.Get([]byte(key), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	value, err := decodeAbandonmentCounter(body)
	return value, true, err
}

func (s *Storage) oldestAbandonments(limit int) ([]Abandonment, error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(abandonmentListPrefix)), nil)
	defer iter.Release()
	var entries []Abandonment
	for len(entries) < limit && iter.Next() {
		entry, err := decodeAbandonment(iter.Key(), iter.Value())
		if err != nil {
			return nil, errDamagedBookkeeping
		}
		entries = append(entries, entry)
	}
	return entries, iter.Error()
}

func (s *Storage) abandonmentCounter(key string) (uint64, error) {
	value, exists, err := s.readAbandonmentCounter(key)
	if !exists && key == abandonmentActive && err == nil {
		return 0, errDamagedBookkeeping
	}
	return value, err
}

func decodeAbandonmentCounter(body []byte) (uint64, error) {
	if len(body) != 8 || binary.BigEndian.Uint64(body) >= math.MaxInt64 {
		return 0, errDamagedBookkeeping
	}
	return binary.BigEndian.Uint64(body), nil
}
