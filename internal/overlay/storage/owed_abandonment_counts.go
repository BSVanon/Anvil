package storage

import (
	"encoding/binary"
	"errors"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const abandonmentActiveReady = "oab:active:ready"
const abandonmentActiveTopicPrefix = "oab:active:topic:"
const abandonmentSkipped = "oab:skipped"
const abandonmentCountsVersion = 2 // Rebuild v1 counts that can include empty-topic entries.

// initializeAbandonmentCounts backfills preexisting lists before serving reads.
// Writers may retry under insertMu if the startup backfill failed.
func (s *Storage) initializeAbandonmentCounts() error {
	ready, err := s.abandonmentCountsReady()
	if err != nil || ready {
		return err
	}
	return s.rebuildAbandonmentCounts()
}

func (s *Storage) abandonmentCountsReady() (bool, error) {
	ready, err := s.db.Get([]byte(abandonmentActiveReady), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return false, nil
	}
	return len(ready) == 1 && ready[0] == abandonmentCountsVersion, err
}

func (s *Storage) dropEmptyOwedKeys(keys [][]byte) error {
	if len(keys) == 0 {
		return nil
	}
	var batch leveldb.Batch
	prior, err := s.abandonmentCounter(abandonmentSkipped)
	if errors.Is(err, errDamagedBookkeeping) {
		_, err = s.reconcileAbandonmentBookkeeping(&batch, nil, uint64(len(keys)))
	} else if err == nil {
		batch.Put([]byte(abandonmentSkipped), binary.BigEndian.AppendUint64(nil, prior+uint64(len(keys))))
	}
	if err == nil {
		for _, key := range keys {
			batch.Delete(key)
		}
		err = s.db.Write(&batch, &opt.WriteOptions{Sync: true})
	}
	if err != nil {
		slog.Warn("overlay invalid debt cleanup failed", "error_class", errclass.ErrorClass(err))
	}
	return err
}

func writeActiveAbandonmentCounts(batch *leveldb.Batch, total uint64, deltas map[string]int, counter func(string) (uint64, error)) error {
	batch.Put([]byte(abandonmentActive), binary.BigEndian.AppendUint64(nil, total))
	for topic, delta := range deltas {
		key := abandonmentActiveTopicPrefix + topic
		prior, err := counter(key)
		if err != nil {
			return err
		}
		count := int(prior) + delta
		switch {
		case count < 0:
			return errDamagedBookkeeping
		case count == 0:
			batch.Delete([]byte(key))
		default:
			batch.Put([]byte(key), binary.BigEndian.AppendUint64(nil, uint64(count)))
		}
	}
	return nil
}

// ActiveAbandonmentCounts reads the total and requested topics from a single
// LevelDB view of the counters.
func (s *Storage) ActiveAbandonmentCounts(topics ...string) (int, map[string]int, error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(abandonmentActive)), nil)
	defer iter.Release()
	read := func(key string) (int, error) {
		if !iter.Seek([]byte(key)) || string(iter.Key()) != key {
			if key == abandonmentActive {
				return 0, errors.Join(errDamagedBookkeeping, iter.Error())
			}
			return 0, iter.Error()
		}
		count, err := decodeAbandonmentCounter(iter.Value())
		return int(count), err
	}
	if !iter.Seek([]byte(abandonmentActiveReady)) || string(iter.Key()) != abandonmentActiveReady ||
		len(iter.Value()) != 1 || iter.Value()[0] != abandonmentCountsVersion {
		return 0, nil, errors.Join(errors.New("storage: active abandonment counts unavailable"), iter.Error())
	}
	total, err := read(abandonmentActive)
	if err != nil {
		return 0, nil, err
	}
	counts := make(map[string]int, len(topics))
	for _, topic := range topics {
		count, err := read(abandonmentActiveTopicPrefix + topic)
		if err != nil {
			return 0, nil, err
		}
		counts[topic] = count
	}
	return total, counts, nil
}
