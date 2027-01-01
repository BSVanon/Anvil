package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// IsOutputProtected reads the persisted first-seen marker for one output.
func (s *Storage) IsOutputProtected(topic string, outpoint *transaction.Outpoint) (bool, error) {
	return ReadOutputProtected(s.db, topic, outpoint)
}

// ReadOutputProtected checks the persisted marker in the caller's read view.
func ReadOutputProtected(view interface {
	Has([]byte, *opt.ReadOptions) (bool, error)
}, topic string, outpoint *transaction.Outpoint) (bool, error) {
	return view.Has(protectedKey(topic, outpoint), nil)
}

// MakeOutputsPublic removes first-seen protection from the given outputs. On
// an active node, each unspent output is also repaired into the public score
// index. Every changed output is committed in its own atomic batch.
func (s *Storage) MakeOutputsPublic(ctx context.Context, topic string, outpoints []*transaction.Outpoint) error {
	for _, outpoint := range outpoints {
		if err := ctx.Err(); err != nil {
			return err
		}
		if outpoint == nil {
			return errors.New("storage: nil outpoint")
		}

		s.insertMu.Lock()
		err := s.makeOutputPublic(topic, outpoint)
		s.insertMu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Storage) makeOutputPublic(topic string, outpoint *transaction.Outpoint) error {
	rec, err := s.loadRecord(outpoint, &topic)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	protected, err := s.IsOutputProtected(topic, outpoint)
	if err != nil {
		return fmt.Errorf("storage: check protected output: %w", err)
	}
	active := s.provenanceActive()
	indexed := false
	if active && !rec.Spent {
		indexed, err = s.db.Has(publicScoreKey(topic, rec.Score, outpoint), nil)
		if err != nil {
			return fmt.Errorf("storage: check public output: %w", err)
		}
	}
	if !protected && (!active || rec.Spent || indexed) {
		return nil
	}

	batch := new(sequenceBatch)
	if protected {
		batch.Delete(protectedKey(topic, outpoint))
		if err := s.addPublicAdmissions(&batch.Batch, topic, 1); err != nil {
			return err
		}
		if err := s.bumpTxidSequences(batch, &outpoint.Txid, topic); err != nil {
			return err
		}
	}
	if active && !rec.Spent && !indexed {
		batch.Put(publicScoreKey(topic, rec.Score, outpoint), nil)
	}
	if err := s.writeSequenceBatch(batch); err != nil {
		return fmt.Errorf("storage: make output public: %w", err)
	}
	return nil
}
