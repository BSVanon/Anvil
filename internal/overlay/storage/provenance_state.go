package storage

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/withheld"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const (
	provenanceStateMigrationDone byte = 1 << iota
	provenanceStateActive

	// A progress key and the final state/delete operations keep every batch at
	// or below the brief's 4096-key ceiling.
	provenanceRecordsPerBatch = 4094
)

// InitializeProvenance performs the once-per-directory conditional migration
// and any required public-index activation before public GASP is registered.
func (s *Storage) InitializeProvenance(ctx context.Context, namedPeers bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.provenanceMu.Lock()
	if namedPeers {
		s.inboundDefault = provenance.IngressMember
	} else {
		s.inboundDefault = provenance.IngressPublic
	}
	s.provenanceMu.Unlock()

	state, err := s.readProvenanceState()
	if err != nil {
		return err
	}
	migrationSkipped, activationSkipped := 0, 0
	if state&provenanceStateMigrationDone == 0 {
		state, migrationSkipped, err = s.runProvenanceMigration(ctx, namedPeers, state)
		if err != nil {
			return err
		}
	}
	if state&provenanceStateActive != 0 {
		s.setProvenanceSkipCounts(migrationSkipped, activationSkipped)
		s.setProvenanceActive()
		return nil
	}
	hasProtected, err := s.hasAnyProtected(ctx)
	if err != nil {
		return err
	}
	if !namedPeers && !hasProtected {
		s.setProvenanceSkipCounts(migrationSkipped, activationSkipped)
		return nil
	}
	activationSkipped, err = s.buildPublicScoreIndex(ctx, state)
	if err != nil {
		return err
	}
	s.setProvenanceSkipCounts(migrationSkipped, activationSkipped)
	s.setProvenanceActive()
	return nil
}

func (s *Storage) readProvenanceState() (byte, error) {
	value, err := s.db.Get(provenanceStateKey, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("storage: read provenance state: %w", err)
	}
	if len(value) != 1 {
		return 0, errors.New("storage: invalid provenance state")
	}
	return value[0], nil
}

func (s *Storage) runProvenanceMigration(ctx context.Context, closed bool, state byte) (byte, int, error) {
	state |= provenanceStateMigrationDone
	if !closed {
		batch := new(leveldb.Batch)
		batch.Put(provenanceStateKey, []byte{state})
		if err := s.writeProvenanceBatch(batch, "migration", 0); err != nil {
			return 0, 0, err
		}
		return state, 0, nil
	}

	progress, err := s.readProgress(provenanceMigrationKey)
	if err != nil {
		return 0, 0, err
	}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixOutput)), nil)
	defer iter.Release()
	valid := iter.First()
	if len(progress) > 0 {
		valid = iter.Seek(keyAfter(progress))
	}
	batch := new(leveldb.Batch)
	processed, inBatch, skipped := 0, 0, 0
	var last []byte
	for valid {
		if err := ctx.Err(); err != nil {
			return 0, skipped, err
		}
		rec, err := decodeRecord(iter.Value())
		if err != nil {
			skipped++
			if topic, op, ok := outputIdentityFromKey(iter.Key()); ok {
				batch.Put(protectedKey(topic, op), nil)
			}
		} else {
			op := rec.outpoint()
			exists, err := s.db.Has(protectedKey(rec.Topic, op), nil)
			if err != nil {
				return 0, skipped, fmt.Errorf("storage: check migrated provenance: %w", err)
			}
			if !exists {
				batch.Put(protectedKey(rec.Topic, op), nil)
			}
		}
		last = append(last[:0], iter.Key()...)
		processed++
		inBatch++
		valid = iter.Next()
		if inBatch == provenanceRecordsPerBatch {
			batch.Put(provenanceMigrationKey, last)
			if err := s.writeProvenanceBatch(batch, "migration", processed); err != nil {
				return 0, skipped, err
			}
			batch.Reset()
			inBatch = 0
		}
	}
	if err := iter.Error(); err != nil {
		return 0, skipped, fmt.Errorf("storage: iterate outputs during provenance migration: %w", err)
	}
	batch.Delete(provenanceMigrationKey)
	batch.Put(provenanceStateKey, []byte{state})
	if err := s.writeProvenanceBatch(batch, "migration", processed); err != nil {
		return 0, skipped, err
	}
	return state, skipped, nil
}

func (s *Storage) buildPublicScoreIndex(ctx context.Context, state byte) (int, error) {
	progress, err := s.readProgress(provenanceActivationKey)
	if err != nil {
		return 0, err
	}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixOutput)), nil)
	defer iter.Release()
	valid := iter.First()
	if len(progress) > 0 {
		valid = iter.Seek(keyAfter(progress))
	}
	batch := new(leveldb.Batch)
	processed, inBatch, skipped := 0, 0, 0
	var last []byte
	for valid {
		if err := ctx.Err(); err != nil {
			return skipped, err
		}
		rec, err := decodeRecord(iter.Value())
		if err != nil {
			skipped++
		} else {
			op := rec.outpoint()
			protected, err := s.db.Has(protectedKey(rec.Topic, op), nil)
			if err != nil {
				return skipped, fmt.Errorf("storage: check protected output during activation: %w", err)
			}
			if !rec.Spent && !protected {
				batch.Put(publicScoreKey(rec.Topic, rec.Score, op), nil)
			}
		}
		last = append(last[:0], iter.Key()...)
		processed++
		inBatch++
		valid = iter.Next()
		if inBatch == provenanceRecordsPerBatch {
			batch.Put(provenanceActivationKey, last)
			if err := s.writeProvenanceBatch(batch, "activation", processed); err != nil {
				return skipped, err
			}
			batch.Reset()
			inBatch = 0
		}
	}
	if err := iter.Error(); err != nil {
		return skipped, fmt.Errorf("storage: iterate outputs during public-index build: %w", err)
	}
	batch.Delete(provenanceActivationKey)
	batch.Put(provenanceStateKey, []byte{state | provenanceStateActive})
	return skipped, s.writeProvenanceBatch(batch, "activation", processed)
}

func (s *Storage) readProgress(key []byte) ([]byte, error) {
	value, err := s.db.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: read provenance progress: %w", err)
	}
	return append([]byte(nil), value...), nil
}

func (s *Storage) writeProvenanceBatch(batch *leveldb.Batch, phase string, processed int) error {
	if batch.Len() > 4096 {
		return fmt.Errorf("storage: %s batch has %d keys", phase, batch.Len())
	}
	if err := s.db.Write(batch, nil); err != nil {
		return fmt.Errorf("storage: write %s batch: %w", phase, err)
	}
	if s.provenanceBatchHook != nil {
		return s.provenanceBatchHook(phase, processed)
	}
	return nil
}

func (s *Storage) hasAnyProtected(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	iter := s.db.NewIterator(util.BytesPrefix([]byte(prefixProtected)), nil)
	found := iter.First()
	err := iter.Error()
	iter.Release()
	return found, err
}

func (s *Storage) hiddenFrom(ctx context.Context, topic string, op *transaction.Outpoint) (bool, error) {
	if !provenance.IsPublicRequest(ctx) {
		return false, nil
	}
	s.provenanceMu.RLock()
	_, topicHasProtected := s.protectedTopic[topic]
	check := s.active || topicHasProtected
	s.provenanceMu.RUnlock()
	if !check {
		return false, nil
	}
	protected, err := s.db.Has(protectedKey(topic, op), nil)
	if err != nil {
		return false, fmt.Errorf("storage: check protected output: %w", err)
	}
	if protected {
		withheld.Increment(withheld.GASPPublic)
	}
	return protected, nil
}

func (s *Storage) provenanceActive() bool {
	s.provenanceMu.RLock()
	defer s.provenanceMu.RUnlock()
	return s.active
}

func (s *Storage) publicListingMode(topic string) (active, hasProtected bool) {
	s.provenanceMu.RLock()
	defer s.provenanceMu.RUnlock()
	_, hasProtected = s.protectedTopic[topic]
	return s.active, hasProtected
}

func (s *Storage) noteProtectedTopic(topic string) {
	s.provenanceMu.Lock()
	s.protectedTopic[topic] = struct{}{}
	s.provenanceMu.Unlock()
}

func (s *Storage) setProvenanceActive() {
	s.provenanceMu.Lock()
	s.active = true
	s.provenanceMu.Unlock()
}

// ProvenanceSkippedRecords reports unreadable records omitted by the boot passes.
func (s *Storage) ProvenanceSkippedRecords() (migration, activation int) {
	s.provenanceMu.RLock()
	defer s.provenanceMu.RUnlock()
	return s.provenanceMigrationSkipped, s.provenanceActivationSkipped
}

func (s *Storage) setProvenanceSkipCounts(migration, activation int) {
	s.provenanceMu.Lock()
	s.provenanceMigrationSkipped = migration
	s.provenanceActivationSkipped = activation
	s.provenanceMu.Unlock()
}

func outputIdentityFromKey(key []byte) (string, *transaction.Outpoint, bool) {
	value := string(key)
	if !strings.HasPrefix(value, prefixOutput) {
		return "", nil, false
	}
	rest := value[len(prefixOutput):]
	separator := strings.LastIndexByte(rest, ':')
	if separator <= 65 || rest[separator-65] != ':' {
		return "", nil, false
	}
	vout, err := strconv.ParseUint(rest[separator+1:], 10, 32)
	if err != nil {
		return "", nil, false
	}
	topic := rest[:separator-65]
	op, err := outpointFromHex(rest[separator-64:separator], uint32(vout))
	return topic, op, err == nil
}

func keyAfter(key []byte) []byte { return append(append([]byte(nil), key...), 0) }
