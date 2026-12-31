package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// topicSizeRecordBytes is the counter's size: the output count and the BEEF
// bytes. It is the form every release reads and keeps; the allowance is
// kept in its own key (topicOverheadKey), so a rollback to a release that does
// not know it still reads, and updates, every counter.
const topicSizeRecordBytes = 16

// TopicSize is a topic's stored-output count and the BEEF bytes charged to it.
// A transaction's stored BEEF is shared across the outputs it newly stores in
// the topic, each charged the size divided by that count and rounded up, so a
// transaction costs about one BEEF per topic however many outputs it has. The
// per-output records and indexes are not in Bytes; Charged adds them for the
// outputs admitted since the allowance began.
type TopicSize struct {
	Outputs uint64
	Bytes   uint64
	// Overhead is the allowance (OutputOverheadBytes) summed over the stored
	// outputs that carry it: those admitted by this version or later. Outputs
	// stored before it are counted as they always were, by their BEEF alone,
	// so an upgrade never moves a topic toward its quota.
	Overhead uint64
}

// outputOverheadBase and outputOverheadPerTopicByte give the disk a stored
// output takes beyond its share of the BEEF: its record and its index entries
// (transaction, topic, merkle state, public-score or protected, and consumer
// keys). The topic's name is written into the record and into each of those
// keys, so the allowance is a constant plus a term for the name. Measured, in
// the largest form an output takes (protected, spent, consumed, mined, at a
// vout past a million), a 1-character name takes about 760 bytes and a
// 50-character one about 1060, which is about 754 + 6 bytes per name byte; the
// constants add a small margin. output_overhead_test.go pins every form.
const (
	outputOverheadBase         uint64 = 780
	outputOverheadPerTopicByte uint64 = 6
)

// OutputOverheadBytes is the allowance the topic's quota counts for each output
// of topic admitted since the allowance began. It is an allowance, not an
// exact size, so a transaction with many small outputs cannot hold far more
// disk than the quota names.
func OutputOverheadBytes(topic string) uint64 {
	return outputOverheadBase + outputOverheadPerTopicByte*uint64(len(topic))
}

// Charged is what the topic's quota counts: the BEEF bytes charged plus the
// allowance for the outputs that carry it. It is the one figure admission, the
// GASP gate and the health report all use. It saturates at the largest uint64.
func (s TopicSize) Charged() uint64 {
	if s.Overhead > math.MaxUint64-s.Bytes {
		return math.MaxUint64
	}
	return s.Bytes + s.Overhead
}

// LegacyOutputs is how many stored outputs are counted without the allowance:
// those stored before this version first ran. topic must be the counter's
// topic.
func (s TopicSize) LegacyOutputs(topic string) uint64 {
	charged := s.Overhead / OutputOverheadBytes(topic)
	if charged >= s.Outputs {
		return 0
	}
	return s.Outputs - charged
}

func topicSizeKey(topic string) []byte { return []byte(prefixTopicSize + topic) }

func encodeTopicSize(size TopicSize) []byte {
	encoded := make([]byte, topicSizeRecordBytes)
	binary.BigEndian.PutUint64(encoded[:8], size.Outputs)
	binary.BigEndian.PutUint64(encoded[8:16], size.Bytes)
	return encoded
}

// decodeTopicSize reads the counter; the allowance is not in it (see
// topicOverheadKey).
func decodeTopicSize(encoded []byte) (TopicSize, error) {
	if len(encoded) != topicSizeRecordBytes {
		return TopicSize{}, errors.New("storage: invalid topic size record")
	}
	return TopicSize{
		Outputs: binary.BigEndian.Uint64(encoded[:8]),
		Bytes:   binary.BigEndian.Uint64(encoded[8:16]),
	}, nil
}

// SetTopicSizeObserver installs the observer for a topic's durable size
// changes. Passing nil removes its observer. The callback runs after the batch
// containing the counter update commits.
func (s *Storage) SetTopicSizeObserver(topic string, observe func(TopicSize)) {
	s.topicSizeObserverMu.Lock()
	defer s.topicSizeObserverMu.Unlock()
	if observe == nil {
		delete(s.topicSizeObservers, topic)
		return
	}
	s.topicSizeObservers[topic] = observe
}

func (s *Storage) notifyTopicSize(topic string) {
	s.topicSizeObserverMu.RLock()
	observe := s.topicSizeObservers[topic]
	s.topicSizeObserverMu.RUnlock()
	if observe == nil {
		return
	}
	size, ok, err := s.TopicStoredSize(topic)
	if err != nil || !ok {
		return
	}
	observe(size)
}

// addTopicSize folds a delta into batch when the topic keeps a counter. It runs
// with insertMu held, so the read-modify-write cannot interleave with another
// writer, and the new value commits in the same batch as the change it counts.
func (s *Storage) addTopicSize(batch *leveldb.Batch, topic string, outputs, bytes, overhead int64) error {
	if outputs == 0 && bytes == 0 && overhead == 0 {
		return nil
	}
	size, ok, err := s.TopicStoredSize(topic)
	if err != nil || !ok {
		return err
	}
	size.Outputs = addClamped(size.Outputs, outputs)
	size.Bytes = addClamped(size.Bytes, bytes)
	size.Overhead = addClamped(size.Overhead, overhead)
	putTopicSize(batch, topic, size)
	return nil
}

func addClamped(value uint64, delta int64) uint64 {
	if delta >= 0 {
		return value + uint64(delta)
	}
	if uint64(-delta) > value {
		return 0
	}
	return value - uint64(-delta)
}

// recordCharge is the BEEF size a record is charged. New records carry it;
// older ones are charged the BEEF size stored now.
func (s *Storage) recordCharge(rec *record) (uint64, error) {
	if rec.Bytes != nil {
		return *rec.Bytes, nil
	}
	txid := rec.outpoint().Txid
	body, err := s.db.Get(beefKey(&txid), nil)
	if err != nil {
		if errors.Is(err, leveldb.ErrNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("storage: read beef size: %w", err)
	}
	return uint64(len(body)), nil
}

// ResetTopicSize zeroes the counter when topic keeps one. It is for the end of
// a topic wipe, so the counter cannot carry drift into the next life of the
// topic.
func (s *Storage) ResetTopicSize(topic string) error {
	return s.resetTopicSize(topic, false)
}

func (s *Storage) resetTopicSize(topic string, deleted bool) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	_, counted, err := s.TopicStoredSize(topic)
	if err != nil || (!counted && !deleted) {
		return err
	}
	batch := new(sequenceBatch)
	if counted {
		putTopicSize(&batch.Batch, topic, TopicSize{})
	}
	if deleted {
		if err := s.bumpTopicSequence(batch, topic); err != nil {
			return err
		}
	}
	if err := s.writeSequenceBatch(batch); err != nil {
		return err
	}
	if counted {
		s.notifyTopicSize(topic)
	}
	return nil
}

const rebuildWritebackBatch = 1024

// RebuildTopicSize recounts topic from its stored records and replaces the
// counter. A record without a stored charge (written before the counter) takes
// an equal, rounded-up share of its transaction's BEEF, split across that
// transaction's records in this topic, and the share is written back into the
// record. Each such BEEF is read once, ever; later rebuilds read only the
// stored charges. The writes after it keep the counter equal to this count.
func (s *Storage) RebuildTopicSize(ctx context.Context, topic string) (TopicSize, error) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	s.topicSizeTrustMu.Lock()
	defer s.topicSizeTrustMu.Unlock()
	delete(s.rebuiltTopicSizes, topic)
	var size TopicSize
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixOutput+topic+":")), nil)
	defer iter.Release()
	batch := new(leveldb.Batch)
	flush := func() error {
		if batch.Len() == 0 {
			return nil
		}
		if err := s.db.Write(batch, nil); err != nil {
			return fmt.Errorf("storage: write topic charges: %w", err)
		}
		batch.Reset()
		return nil
	}
	// Records of one transaction are adjacent under ovl3:<topic>:<txid>:.
	var group []legacyCharge
	var groupTxid string
	closeGroup := func() error {
		if len(group) == 0 {
			return nil
		}
		defer func() { group = group[:0] }()
		beefBytes, err := s.recordCharge(&record{TxidHex: groupTxid})
		if err != nil {
			return err
		}
		share := (beefBytes + uint64(len(group)) - 1) / uint64(len(group))
		for _, item := range group {
			item.rec.Bytes = &share
			body, err := encodeRecord(item.rec)
			if err != nil {
				return fmt.Errorf("storage: encode record: %w", err)
			}
			batch.Put(item.key, body)
			size.Bytes += share
		}
		if batch.Len() >= rebuildWritebackBatch {
			return flush()
		}
		return nil
	}
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return TopicSize{}, err
		}
		rec, err := decodeRecord(iter.Value())
		if err != nil {
			// An unreadable record is skipped here; the delete path cannot
			// read it either.
			continue
		}
		if rec.Topic != topic {
			continue
		}
		size.Outputs++
		size.Overhead += rec.overhead()
		if rec.Bytes != nil {
			size.Bytes += *rec.Bytes
			continue
		}
		if rec.TxidHex != groupTxid {
			if err := closeGroup(); err != nil {
				return TopicSize{}, err
			}
			groupTxid = rec.TxidHex
		}
		group = append(group, legacyCharge{key: append([]byte(nil), iter.Key()...), rec: rec})
	}
	if err := iter.Error(); err != nil {
		return TopicSize{}, fmt.Errorf("storage: iterate topic for size: %w", err)
	}
	if err := closeGroup(); err != nil {
		return TopicSize{}, err
	}
	putTopicSize(batch, topic, size)
	if err := flush(); err != nil {
		return TopicSize{}, err
	}
	s.rebuiltTopicSizes[topic] = true
	return size, nil
}

// TopicSizeRebuilt reports whether this process completed a successful recount
// for topic. A persisted counter alone is not trusted after a failed boot
// rebuild because it may describe an earlier on-disk state.
func (s *Storage) TopicSizeRebuilt(topic string) bool {
	s.topicSizeTrustMu.RLock()
	defer s.topicSizeTrustMu.RUnlock()
	return s.rebuiltTopicSizes[topic]
}

// RebuiltTopicStoredSize reads a counter only when the successful recount that
// established its trust cannot be interleaved with this read.
func (s *Storage) RebuiltTopicStoredSize(topic string) (TopicSize, bool, error) {
	s.topicSizeTrustMu.RLock()
	defer s.topicSizeTrustMu.RUnlock()
	if !s.rebuiltTopicSizes[topic] {
		return TopicSize{}, false, nil
	}
	return s.TopicStoredSize(topic)
}

type legacyCharge struct {
	key []byte
	rec *record
}
