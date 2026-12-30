package storage

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const abandonmentLimit = 10_000
const abandonmentSequence = "oab:sequence"
const abandonmentActive = "oab:active"
const abandonmentTopicPrefix = "oab:topic:"
const abandonmentListPrefix = "oab:list:"
const legacyWithoutBEEFCounter = "oab:legacy_without_beef"

var errMissingAbandonmentTopic = errors.New("storage: missing abandonment topic")

const AbandonmentUndecodable = "undecodable_owed_record"
const AbandonmentDamagedParent = "damaged_parent_link"
const AbandonmentDamagedDeclared = "damaged_declared_record"
const AbandonmentDamagedOutput = "damaged_admission_output"
const AbandonmentDamagedConsumed = "damaged_consumed_outputs"
const AbandonmentDamagedIndex = "damaged_txid_index"
const AbandonmentDamagedFence = "damaged_applied_fence"
const AbandonmentBookkeepingReset = "bookkeeping_reset"
const AbandonmentUnreadableBEEF = "unreadable_admission_beef"
const AbandonmentUnreadableSpendBEEF = "unreadable_spending_beef"
const AbandonmentMissingBEEF = "missing_admission_beef"
const AbandonmentLegacyWithoutBEEF = "legacy_without_beef"

// Abandonment is an operator record. An undecodable debt has no trusted vout.
type Abandonment struct {
	OwedPair
	Vout       *uint32 `json:"vout,omitempty"`
	Service    string  `json:"service,omitempty"`
	ErrorClass string  `json:"error_class"`
	sequence   uint64
}

func (s *Storage) AbandonLookup(pair OwedPair, failure AbandonedLookup) (bool, error) {
	return s.AbandonLookupGuarded(pair, failure, nil)
}

// AbandonLookupGuarded lets a service hold its availability lock through the
// write. The guard runs under insertMu and must not call a storage writer.
func (s *Storage) AbandonLookupGuarded(pair OwedPair, failure AbandonedLookup, guard func(func() error) error) (bool, error) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	record, err := s.ReadOwed(pair)
	if err != nil || record == nil {
		return false, err
	}
	var pairCounted bool
	for _, prior := range record.Abandoned {
		// A prior disposition can close a damage receipt only for the same correction.
		if sameSpendingBEEFDamage(prior, failure) ||
			(prior.Vout == failure.Vout && prior.Service == failure.Service &&
				prior.Correction == failure.Correction && (!failure.Correction || prior.ErrorClass == failure.ErrorClass) &&
				prior.ErrorClass != AbandonmentUnreadableSpendBEEF && failure.ErrorClass != AbandonmentUnreadableSpendBEEF) {
			return false, nil
		}
		pairCounted = pairCounted || (prior.ErrorClass == failure.ErrorClass && pairWideAbandonment(failure.ErrorClass))
	}
	record.Abandoned = append(record.Abandoned, failure)
	body, err := marshalOwedRecord(*record)
	if err != nil {
		return false, err
	}
	batch := new(leveldb.Batch)
	batch.Put(owedKey(pair.Topic, &pair.Txid), body)
	write := func() error {
		if failure.ErrorClass == AbandonmentLegacyWithoutBEEF {
			// The owed record carries the per-output dispositions. Its first
			// legacy disposition and the pair count commit in the same batch.
			if !pairCounted {
				count, err := s.abandonmentCounter(legacyWithoutBEEFCounter)
				if errors.Is(err, errDamagedBookkeeping) {
					var repair leveldb.Batch
					if _, err := s.reconcileAbandonmentBookkeeping(&repair, nil, 0); err != nil {
						return err
					}
					if err := batch.Replay(&repair); err != nil {
						return err
					}
					*batch = repair
				} else if err != nil {
					return err
				}
				batch.Put([]byte(legacyWithoutBEEFCounter), binary.BigEndian.AppendUint64(nil, count+1))
			}
			return s.db.Write(batch, &opt.WriteOptions{Sync: true})
		}
		if pairCounted {
			return s.db.Write(batch, &opt.WriteOptions{Sync: true})
		}
		return s.writeAbandonment(batch, Abandonment{
			OwedPair: pair, Vout: &failure.Vout, Service: failure.Service, ErrorClass: failure.ErrorClass,
		})
	}
	if guard != nil {
		err = guard(write)
	} else {
		err = write()
	}
	return err == nil && !pairCounted, err
}

// DropUndecodableOwed atomically settles and counts only a damaged value.
func (s *Storage) DropUndecodableOwed(pair OwedPair, retire func() error) (bool, error) {
	return s.dropUndecodableOwed(pair, retire, false)
}

func (s *Storage) dropUndecodableOwed(pair OwedPair, retire func() error, invalidateCoverage bool) (bool, error) {
	if pair.Topic == "" {
		return false, errMissingAbandonmentTopic
	}
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	_, err := s.ReadOwed(pair)
	if !errors.Is(err, ErrUndecodableOwed) {
		return false, err
	}
	applied, err := s.db.Has(appliedKey(pair.Topic, &pair.Txid), nil)
	if err != nil {
		return false, err
	}
	if applied && retire != nil {
		if err := retire(); err != nil {
			return false, err
		}
	}
	batch := new(leveldb.Batch)
	batch.Delete(owedKey(pair.Topic, &pair.Txid))
	if invalidateCoverage {
		if err := s.stageDeclaredCoverageInvalidation(batch, pair.Topic); err != nil {
			return false, err
		}
	}
	if err := s.writeAbandonment(batch, Abandonment{OwedPair: pair, ErrorClass: AbandonmentUndecodable}); err != nil {
		return false, err
	}
	s.changeOwed(pair.Topic, -1)
	return true, nil
}

// DropDamagedParent removes a terminal link from an already staged child. The
// updated debt and the disposition commit together, so retries cannot recount it.
func (s *Storage) DropDamagedParent(pair OwedPair, parent transaction.Outpoint) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	record, err := s.ReadOwed(pair)
	if err != nil || record == nil {
		return err
	}
	parents := slices.DeleteFunc(record.Parents, func(point *transaction.Outpoint) bool {
		return point != nil && *point == parent
	})
	if len(parents) == len(record.Parents) {
		return nil
	}
	record.Parents = parents
	body, err := marshalOwedRecord(*record)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Put(owedKey(pair.Topic, &pair.Txid), body)
	return s.writeAbandonment(batch, Abandonment{OwedPair: pair, ErrorClass: AbandonmentDamagedParent})
}

func (s *Storage) writeAbandonment(batch *leveldb.Batch, entry Abandonment) error {
	if err := s.stageAbandonments(batch, []Abandonment{entry}); err != nil {
		return err
	}
	return s.db.Write(batch, &opt.WriteOptions{Sync: true})
}

// stageAbandonments adds lifetime counts and bounded active history to a batch
// which the caller writes under insertMu.
func (s *Storage) stageAbandonments(batch *leveldb.Batch, entries []Abandonment) error {
	if len(entries) == 0 {
		return nil
	}
	var changes leveldb.Batch
	ready, err := s.abandonmentCountsReady()
	if err != nil {
		return err
	}
	if ready {
		err = s.appendAbandonments(&changes, entries, s.abandonmentCounter, nil)
	}
	if !ready || errors.Is(err, errDamagedBookkeeping) {
		changes.Reset()
		_, err = s.reconcileAbandonmentBookkeeping(&changes, entries, 0)
	}
	if err != nil {
		return err
	}
	// Replay bookkeeping first in the same write as the primary mutation.
	err = batch.Replay(&changes)
	*batch = changes
	return err
}

func (s *Storage) appendAbandonments(batch *leveldb.Batch, entries []Abandonment, counter func(string) (uint64, error), retained []Abandonment) error {
	if len(entries) == 0 {
		return nil
	}
	seq, err := counter(abandonmentSequence)
	if err != nil {
		return err
	}
	active, err := counter(abandonmentActive)
	if err != nil {
		return err
	}
	if seq < active {
		return errDamagedBookkeeping
	}
	deltas := make(map[string]int)
	lifetime := make(map[string]int)
	keep := min(len(entries), abandonmentLimit)
	for i := range entries {
		entry := &entries[i]
		if entry.Topic != "" {
			lifetime[entry.Topic]++
		}
		if i < len(entries)-keep {
			continue
		}
		body, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		batch.Put(abandonmentListKey(seq+uint64(i)+1), body)
		if entry.Topic != "" {
			deltas[entry.Topic]++
		}
	}
	for topic, delta := range lifetime {
		key := abandonmentTopicPrefix + topic
		count, err := counter(key)
		if err != nil {
			return err
		}
		if retained == nil && count == 0 {
			activeTopic, err := counter(abandonmentActiveTopicPrefix + topic)
			if err != nil {
				return err
			}
			if activeTopic > 0 {
				return errDamagedBookkeeping
			}
		}
		batch.Put([]byte(key), binary.BigEndian.AppendUint64(nil, count+uint64(delta)))
	}
	batch.Put([]byte(abandonmentSequence), binary.BigEndian.AppendUint64(nil, seq+uint64(len(entries))))
	total := active + uint64(keep)
	if total > abandonmentLimit {
		excess := int(total - abandonmentLimit)
		if retained == nil {
			var err error
			retained, err = s.oldestAbandonments(excess)
			if err != nil {
				return err
			}
		}
		if len(retained) < excess {
			return errDamagedBookkeeping
		}
		for _, oldest := range retained[:excess] {
			batch.Delete(abandonmentListKey(oldest.sequence))
			if oldest.Topic != "" {
				deltas[oldest.Topic]--
			}
		}
		total = abandonmentLimit
	}
	return writeActiveAbandonmentCounts(batch, total, deltas, counter)
}

func abandonmentListKey(seq uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(abandonmentListPrefix), seq)
}

// LegacyWithoutBEEFCount reads the durable count of swept pairs missing BEEF.
func (s *Storage) LegacyWithoutBEEFCount() (int, error) {
	count, err := s.abandonmentCounter(legacyWithoutBEEFCounter)
	return int(count), err
}

// AbandonmentCount reads the lifetime total, or the total for specific topics.
func (s *Storage) AbandonmentCount(topics ...string) (int, error) {
	if len(topics) == 0 {
		count, err := s.abandonmentCounter(abandonmentSequence)
		return int(count), err
	}
	var total uint64
	for _, topic := range topics {
		count, err := s.abandonmentCounter(abandonmentTopicPrefix + topic)
		if err != nil {
			return 0, err
		}
		total += count
	}
	return int(total), nil
}

// Abandonments reads the bounded operator history oldest first.
func (s *Storage) Abandonments() ([]Abandonment, error) {
	iter := s.db.NewIterator(util.BytesPrefix([]byte(abandonmentListPrefix)), nil)
	defer iter.Release()
	var entries []Abandonment
	skipped := false
	for iter.Next() {
		entry, err := decodeAbandonment(iter.Key(), iter.Value())
		if errors.Is(err, errMissingAbandonmentTopic) {
			skipped = true
			continue
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	if skipped {
		s.insertMu.Lock()
		defer s.insertMu.Unlock()
		if err := s.rebuildAbandonmentCounts(); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func decodeAbandonment(key, body []byte) (Abandonment, error) {
	var entry Abandonment
	if len(key) != len(abandonmentListPrefix)+8 {
		return entry, errors.New("storage: invalid abandonment key")
	}
	if err := json.Unmarshal(body, &entry); err != nil {
		return entry, err
	}
	if entry.Topic == "" && entry.ErrorClass != AbandonmentBookkeepingReset {
		return entry, errMissingAbandonmentTopic
	}
	entry.sequence = binary.BigEndian.Uint64(key[len(abandonmentListPrefix):])
	return entry, nil
}

// ResolveAbandonment removes one snapshot entry without changing lifetime totals.
func (s *Storage) ResolveAbandonment(entry Abandonment) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	key := abandonmentListKey(entry.sequence)
	body, err := s.db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored Abandonment
	if err := json.Unmarshal(body, &stored); err != nil {
		return err
	}
	if err := s.initializeAbandonmentCounts(); err != nil {
		return err
	}
	count, err := s.abandonmentCounter(abandonmentActive)
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	batch.Delete(key)
	if count == 0 {
		return errors.New("storage: missing active abandonment count")
	}
	if err := writeActiveAbandonmentCounts(batch, count-1, map[string]int{stored.Topic: -1}, s.abandonmentCounter); err != nil {
		return err
	}
	return s.db.Write(batch, &opt.WriteOptions{Sync: true})
}
