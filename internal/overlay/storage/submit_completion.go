package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/BSVanon/Anvil/internal/overlay/overlayctx"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const owedPrefix = "owe:"
const owedRecordVersion = 1

// ErrAppliedInFlight means another submit has already written the topic fence.
var ErrAppliedInFlight = overlayctx.ErrAppliedInFlight

type OwedRecord struct {
	Vouts      []uint32                `json:"vouts"`
	Parents    []*transaction.Outpoint `json:"parents"`
	Intent     *overlayctx.IntentToken `json:"intent,omitempty"`
	BootSweep  bool                    `json:"boot_sweep,omitempty"`
	BEEFLength *int                    `json:"beef_length,omitempty"`
	Abandoned  []AbandonedLookup       `json:"abandoned,omitempty"`
	Failures   []OwedLookupFailure     `json:"failures,omitempty"`
}

func encodeOwedRecord(ctx context.Context, outputs []uint32, parents []*transaction.Outpoint) ([]byte, error) {
	record := OwedRecord{
		Vouts:   append([]uint32{}, outputs...),
		Parents: append([]*transaction.Outpoint{}, parents...),
	}
	if token, ok := overlayctx.IntentTokenFromContext(ctx); ok {
		record.Intent = &token
	}
	if length, ok := overlayctx.AdmissionBEEFLength(ctx); ok {
		record.BEEFLength = &length
	}
	return marshalOwedRecord(record)
}

func marshalOwedRecord(record OwedRecord) ([]byte, error) {
	body, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("storage: encode owed record: %w", err)
	}
	return append([]byte{owedRecordVersion}, body...), nil
}

func decodeOwedRecord(body []byte) (OwedRecord, error) {
	var record OwedRecord
	if len(body) == 0 || body[0] != owedRecordVersion {
		return record, errors.New("storage: unknown owed record version")
	}
	dec := json.NewDecoder(bytes.NewReader(body[1:]))
	if err := dec.Decode(&record); err != nil {
		return record, fmt.Errorf("storage: decode owed record: %w", err)
	}
	if dec.InputOffset() != int64(len(body)-1) || record.Vouts == nil || record.Parents == nil {
		return record, errors.New("storage: invalid owed record")
	}
	for _, parent := range record.Parents {
		if parent == nil {
			return record, errors.New("storage: invalid owed parent")
		}
	}
	return record, nil
}

func owedKey(topic string, txid *chainhash.Hash) []byte {
	return []byte(owedPrefix + topic + ":" + txid.String())
}

// HasOwed reports whether this transaction's topic still needs completion.
func (s *Storage) HasOwed(topic string, txid *chainhash.Hash) (bool, error) {
	if txid == nil {
		return false, errors.New("storage: nil owed transaction")
	}
	return s.db.Has(owedKey(topic, txid), nil)
}

func (s *Storage) checkAppliedFence(topic string, txid *chainhash.Hash) error {
	if txid == nil {
		return nil
	}
	exists, err := s.db.Has(appliedKey(topic, txid), nil)
	if err != nil {
		return fmt.Errorf("storage: check applied fence: %w", err)
	}
	if exists {
		return ErrAppliedInFlight
	}
	return nil
}

// InsertAppliedTransaction is the engine's final step for a topic.
func (s *Storage) InsertAppliedTransaction(ctx context.Context, tx *overlay.AppliedTransaction) error {
	return s.SettleOwed(ctx, tx, false)
}

// SettleOwed finishes replay and invalidates declared coverage if the lookup was absent.
func (s *Storage) SettleOwed(ctx context.Context, tx *overlay.AppliedTransaction, invalidateCoverage bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tx == nil || tx.Txid == nil {
		return errors.New("storage: nil applied transaction")
	}
	if err := s.finishApplied(tx, invalidateCoverage); err != nil {
		return err
	}
	overlayctx.NotifyTopicCommitted(ctx, tx.Topic)
	return nil
}

func (s *Storage) finishApplied(tx *overlay.AppliedTransaction, invalidateCoverage bool) error {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	owed, err := s.HasOwed(tx.Topic, tx.Txid)
	if err != nil {
		return fmt.Errorf("storage: check owed record: %w", err)
	}
	batch := new(leveldb.Batch)
	batch.Put(appliedKey(tx.Topic, tx.Txid), nil)
	if owed {
		batch.Delete(owedKey(tx.Topic, tx.Txid))
	}
	var opts *opt.WriteOptions
	if owed && invalidateCoverage {
		if err := s.stageDeclaredCoverageInvalidation(batch, tx.Topic); err != nil {
			return err
		}
		opts = &opt.WriteOptions{Sync: true}
	}
	if err := s.db.Write(batch, opts); err != nil {
		return fmt.Errorf("storage: complete applied transaction: %w", err)
	}
	if owed {
		s.changeOwed(tx.Topic, -1)
	}
	return nil
}

// DoesAppliedTransactionExist recognizes the fence even while completion is owed.
func (s *Storage) DoesAppliedTransactionExist(ctx context.Context, tx *overlay.AppliedTransaction) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if tx == nil || tx.Txid == nil {
		return false, errors.New("storage: nil applied transaction")
	}
	// Debt is inserted with the fence and can only clear after it exists.
	applied, err := s.db.Has(appliedKey(tx.Topic, tx.Txid), nil)
	var owed bool
	if err == nil && applied {
		owed, err = s.HasOwed(tx.Topic, tx.Txid)
	}
	if err != nil {
		return applied, fmt.Errorf("storage: check applied transaction: %w", err)
	}
	if applied && !owed {
		overlayctx.NotifyTopicCommitted(ctx, tx.Topic)
	}
	return applied, nil
}

// UnionConsumedBy links the supplied owed outputs if both ends still exist.
func (s *Storage) UnionConsumedBy(ctx context.Context, parent *transaction.Outpoint, topic string, add []*transaction.Outpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if parent == nil {
		return errors.New("storage: nil outpoint")
	}
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	exists, _, _, err := s.CompletionOutput(topic, parent)
	if err != nil || !exists {
		return err
	}
	batch := new(sequenceBatch)
	owedByTx := make(map[chainhash.Hash]map[uint32]struct{})
	for _, child := range add {
		if child == nil {
			continue
		}
		exists, err := s.db.Has(outputKey(topic, child), nil)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		owed, cached := owedByTx[child.Txid]
		if !cached {
			owed, err = s.readOwedVouts(topic, &child.Txid)
			if err != nil {
				return err
			}
			owedByTx[child.Txid] = owed
		}
		if _, pending := owed[child.Index]; pending {
			batch.Put(consumerKey(topic, parent, child), nil)
		}
	}
	if batch.Len() == 0 {
		return nil
	}
	if err := s.bumpTxidSequences(batch, &parent.Txid, topic); err != nil {
		return err
	}
	return s.writeSequenceBatch(batch)
}

func (s *Storage) readOwedVouts(topic string, txid *chainhash.Hash) (map[uint32]struct{}, error) {
	record, err := s.ReadOwed(OwedPair{topic, *txid})
	if err != nil || record == nil {
		return nil, err
	}
	vouts := make(map[uint32]struct{}, len(record.Vouts))
	for _, vout := range record.Vouts {
		vouts[vout] = struct{}{}
	}
	return vouts, nil
}

type completionState struct {
	owed int
	gen  uint64
}

type completionCounters struct {
	mu           sync.Mutex
	topics       map[string]completionState
	all          completionState
	waitTopics   func() []string
	invalid      bool
	failedTopics map[string]bool
	ready        bool
	epoch        uint64
}

// BeginCompletionBoot holds all claims false during engine construction.
func (s *Storage) BeginCompletionBoot() {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	c := &s.completion
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready = false
	c.epoch++
}

// LoadCompletionCounts publishes the durable debt remaining after boot replay.
func (s *Storage) LoadCompletionCounts(sweepOK bool, failedTopics map[string]bool) {
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	topics := make(map[string]completionState)
	var all completionState
	var emptyKeys [][]byte
	invalid := !sweepOK
	iter := s.db.NewIterator(util.BytesPrefix([]byte(owedPrefix)), nil)
	defer iter.Release()
	for iter.Next() {
		if pair, ok := parseOwedKey(iter.Key()); ok {
			if pair.Topic == "" {
				emptyKeys = append(emptyKeys, bytes.Clone(iter.Key()))
				continue
			}
			state := topics[pair.Topic]
			state.owed++
			topics[pair.Topic] = state
		} else {
			invalid = true
		}
		all.owed++
	}
	cleanupErr := s.dropEmptyOwedKeys(emptyKeys)
	c := &s.completion
	c.mu.Lock()
	defer c.mu.Unlock()
	c.topics, c.all = topics, all
	c.invalid = invalid || iter.Error() != nil || cleanupErr != nil
	c.failedTopics = failedTopics
	c.ready = true
	c.epoch++
}

// changeOwed runs under insertMu. Readers only acquire the counter lock.
func (s *Storage) changeOwed(topic string, delta int) {
	c := &s.completion
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ready {
		return
	}
	state := c.topics[topic]
	state.owed += delta
	state.gen++
	c.topics[topic] = state
	c.all.owed += delta
	c.all.gen++
}

func (s *Storage) OwedCount(topics ...string) int {
	c := &s.completion
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(topics) == 0 {
		return c.all.owed
	}
	count := 0
	for _, topic := range topics {
		count += c.topics[topic].owed
	}
	return count
}

func (s *Storage) BeginCompletionClaim(topics ...string) func() bool {
	snapshot := s.BeginCompletionSnapshot(topics...)
	return func() bool {
		_, _, current := snapshot()
		return current
	}
}

// BeginCompletionSnapshot reports count, readability and claim validity from
// the same emission-side read.
func (s *Storage) BeginCompletionSnapshot(topics ...string) func() (count int, readable, current bool) {
	snapshot := s.beginCompletionStatus(topics)
	return func() (int, bool, bool) {
		count, _, readable, current := snapshot()
		return count, readable, current
	}
}

// SetCompletionWaitTopics identifies topics whose absent lookup makes their
// debt relevant to that topic and to doctor, but irrelevant to public health.
func (s *Storage) SetCompletionWaitTopics(waitTopics func() []string) {
	c := &s.completion
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waitTopics = waitTopics
	c.epoch++
}

// BeginCompletionStatus brackets an operator report of active and waiting debt.
func (s *Storage) BeginCompletionStatus() func() (count, waiting int, readable, current bool) {
	return s.beginCompletionStatus(nil)
}

func (s *Storage) beginCompletionStatus(topics []string) func() (int, int, bool, bool) {
	c := &s.completion
	read := func() (completionState, int, bool, uint64) {
		c.mu.Lock()
		defer c.mu.Unlock()
		readable := c.ready && !c.invalid
		if len(topics) == 0 {
			state := c.all
			waiting, failed := 0, len(c.failedTopics)
			if c.waitTopics != nil {
				for _, topic := range c.waitTopics() {
					wait := c.topics[topic]
					waiting += wait.owed
					state.owed -= wait.owed
					state.gen -= wait.gen
					if c.failedTopics[topic] {
						failed--
					}
				}
			}
			return state, waiting, readable && failed == 0, c.epoch
		}
		var state completionState
		for _, topic := range topics {
			readable = readable && !c.failedTopics[topic]
			current := c.topics[topic]
			state.owed += current.owed
			state.gen += current.gen
		}
		return state, 0, readable, c.epoch
	}
	before, _, ok, epoch := read()
	return func() (int, int, bool, bool) {
		after, waiting, readable, currentEpoch := read()
		return after.owed, waiting, readable, ok && readable && before.owed == 0 && before == after && epoch == currentEpoch
	}
}
