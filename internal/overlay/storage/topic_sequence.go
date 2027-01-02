package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// ErrMalformedTopicSequence means the durable revision cannot be captured.
var ErrMalformedTopicSequence = &errclass.FixedClass{Class: "storage_malformed_topic_sequence", Message: "storage: invalid topic sequence"}

// TopicSequence reads the topic's durable engine revision. A fresh topic starts at zero.
func (s *Storage) TopicSequence(topic string) (uint64, error) {
	return readTopicSequence(s.db, prefixTopicSequence+topic)
}

// PublicAdmissionSeq reads the topic's public admission sequence on a snapshot.
// Databases without the sequence start at zero. On intact data, equality
// between snapshots proves there was no public admission through the storage
// write paths. On inconsistent data, such as an orphan protected marker or a
// record without an index, the focus class can change independently of the
// sequence. Callers also compare the focus result itself.
func PublicAdmissionSeq(view FocusView, topic string) (uint64, error) {
	return readTopicSequence(view, prefixPublicAdmissionSeq+topic)
}

func readTopicSequence(view interface {
	Get([]byte, *opt.ReadOptions) ([]byte, error)
}, key string) (uint64, error) {
	body, err := view.Get([]byte(key), nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(body) != 8 {
		return 0, ErrMalformedTopicSequence
	}
	return binary.BigEndian.Uint64(body), nil
}

// addPublicAdmissions stages the new sequence in the batch that admits outputs.
// Live writes hold insertMu. Offline migration has exclusive write access.
func (s *Storage) addPublicAdmissions(batch *leveldb.Batch, topic string, count uint64) error {
	key := prefixPublicAdmissionSeq + topic
	seq, err := readTopicSequence(s.db, key)
	if err != nil {
		return fmt.Errorf("storage: read public admission sequence: %w", err)
	}
	if count > math.MaxUint64-seq {
		return errors.New("storage: public admission sequence exhausted")
	}
	batch.Put([]byte(key), binary.BigEndian.AppendUint64(nil, seq+count))
	return nil
}

// TopicSequenceRepairs counts repairs committed by this storage instance.
func (s *Storage) TopicSequenceRepairs() uint64 { return s.sequenceRepairs.Load() }

// TopicRevision identifies a captured revision for one topic on its storage instance.
type TopicRevision struct {
	store        *Storage
	topic        string
	seq, repairs uint64
}

// CaptureTopicRevision reads the topic sequence and committed repair count together.
func (s *Storage) CaptureTopicRevision(topic string) (TopicRevision, error) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()

	seq, err := s.TopicSequence(topic)
	if err != nil {
		return TopicRevision{}, err
	}
	return TopicRevision{store: s, topic: topic, seq: seq, repairs: s.TopicSequenceRepairs()}, nil
}

type sequenceBatch struct {
	leveldb.Batch
	repairs uint64
}

func (s *Storage) writeSequenceBatch(batch *sequenceBatch) error {
	if err := s.db.Write(&batch.Batch, nil); err != nil {
		return err
	}
	if batch.repairs != 0 {
		s.sequenceRepairs.Add(batch.repairs)
	}
	return nil
}

func (s *Storage) bumpTopicSequence(batch *sequenceBatch, topic string) error {
	seq, err := s.TopicSequence(topic)
	if err != nil && !errors.Is(err, ErrMalformedTopicSequence) {
		return err
	}
	if err == nil && seq != math.MaxUint64 {
		seq++
	} else {
		// Repair into the high half. A normal counter starts at zero.
		var draw [8]byte
		for {
			if _, err := io.ReadFull(s.topicSequenceRandom, draw[:]); err != nil {
				return fmt.Errorf("storage: generate topic sequence: %w", err)
			}
			seq = binary.BigEndian.Uint64(draw[:]) | 1<<63
			if seq != math.MaxUint64 {
				break
			}
		}
		batch.repairs++
	}
	batch.Put([]byte(prefixTopicSequence+topic), binary.BigEndian.AppendUint64(nil, seq))
	return nil
}

// bumpTxidSequences runs under insertMu. The on-disk index includes outputs
// being deleted. changedTopics also covers the primary rows staged in the batch.
func (s *Storage) bumpTxidSequences(batch *sequenceBatch, txid *chainhash.Hash, changedTopics ...string) error {
	topics := make(map[string]struct{}, len(changedTopics))
	for _, topic := range changedTopics {
		topics[topic] = struct{}{}
	}
	prefix := txidIndexPrefix(txid)
	iter := s.db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	for iter.Next() {
		if topic, _, ok := parseTxidIndexKey(iter.Key(), string(prefix)); ok {
			topics[topic] = struct{}{}
		}
	}
	if err := iter.Error(); err != nil {
		return err
	}
	for topic := range topics {
		if err := s.bumpTopicSequence(batch, topic); err != nil {
			return err
		}
	}
	return nil
}

// CommitIfRevision writes a topic's annotation batch if its sequence and the
// storage instance's committed repair count still match the capture.
func (s *Storage) CommitIfRevision(topic string, rev TopicRevision, batch *leveldb.Batch) (bool, error) {
	if batch == nil {
		return false, errors.New("storage: nil annotation batch")
	}
	s.insertMu.Lock()
	defer s.insertMu.Unlock()

	keys := annotationBatchKeys{
		batchPrefix:   batchAnnotators.lookup(topic).prefix,
		spendPrefix:   spendAnnotators.lookup(topic).prefix,
		derivedPrefix: derivedPrefixes.lookup(topic).prefix,
	}
	if err := batch.Replay(&keys); err != nil {
		return false, err
	}
	if keys.invalid {
		return false, errAnnotationKey
	}
	if rev.store != s || rev.topic != topic || s.TopicSequenceRepairs() != rev.repairs {
		return false, nil
	}
	current, err := s.TopicSequence(topic)
	if errors.Is(err, ErrMalformedTopicSequence) {
		return false, nil
	}
	if err != nil || current != rev.seq {
		return false, err
	}
	if batch.Len() == 0 {
		return true, nil
	}
	if err := s.db.Write(batch, nil); err != nil {
		return false, err
	}
	return true, nil
}

type annotationBatchKeys struct {
	batchPrefix, spendPrefix, derivedPrefix string
	invalid                                 bool
}

func (k *annotationBatchKeys) Put(key, _ []byte) { k.Delete(key) }
func (k *annotationBatchKeys) Delete(key []byte) {
	allowed := (k.batchPrefix != "" && strings.HasPrefix(string(key), k.batchPrefix)) ||
		(k.spendPrefix != "" && strings.HasPrefix(string(key), k.spendPrefix)) ||
		(k.derivedPrefix != "" && strings.HasPrefix(string(key), k.derivedPrefix))
	k.invalid = k.invalid || !allowed
}

// CommitDerivedPage prepares and commits one bounded derived page with engine
// mutations excluded. Use after optimistic revision retries are exhausted.
// prepare must open a fresh view and must not call back into Storage.
func (s *Storage) CommitDerivedPage(topic string, prepare func() (*leveldb.Batch, error)) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	if _, err := s.TopicSequence(topic); err != nil {
		return err
	}
	batch, err := prepare()
	if err != nil {
		return err
	}
	keys := annotationBatchKeys{derivedPrefix: derivedPrefixes.lookup(topic).prefix}
	if err := batch.Replay(&keys); err != nil {
		return err
	}
	if keys.invalid {
		return errAnnotationKey
	}
	if batch.Len() == 0 {
		return nil
	}
	return s.db.Write(batch, nil)
}
