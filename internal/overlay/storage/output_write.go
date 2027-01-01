package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// InsertOutputs atomically writes each first-seen output, its ordinary
// indexes, and any provenance/index sentinel required by the node's mode.
func (s *Storage) InsertOutputs(
	ctx context.Context,
	topic string,
	txid *chainhash.Hash,
	outputs []uint32,
	outpointsConsumed []*transaction.Outpoint,
	beef *transaction.Beef,
	ancillaryTxids []*chainhash.Hash,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if txid == nil {
		return errors.New("storage: nil txid")
	}

	annotations, err := s.annotateOutputs(topic, txid, outputs, beef)
	if err != nil {
		return err
	}

	ingress, ok := provenance.IngressFrom(ctx)
	if !ok {
		s.provenanceMu.RLock()
		ingress = s.inboundDefault
		s.provenanceMu.RUnlock()
	}
	protected := ingress == provenance.IngressMember
	active := s.provenanceActive()

	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	if err := s.checkAppliedFence(topic, txid); err != nil {
		return err
	}

	newVouts := make([]uint32, 0, len(outputs))
	seen := make(map[uint32]struct{}, len(outputs))
	for _, vout := range outputs {
		if _, duplicate := seen[vout]; duplicate {
			continue
		}
		seen[vout] = struct{}{}
		op := &transaction.Outpoint{Txid: *txid, Index: vout}
		exists, err := s.db.Has(outputKey(topic, op), nil)
		if err != nil {
			return fmt.Errorf("storage: check existing output: %w", err)
		}
		if !exists {
			newVouts = append(newVouts, vout)
		}
	}
	batch := new(sequenceBatch)
	var beefBytes uint64
	if beef != nil {
		bb, err := StorableBEEFBytes(beef, txid)
		if err != nil {
			return fmt.Errorf("storage: serialise beef: %w", err)
		}
		batch.Put(beefKey(txid), bb)
		putGASPNodeSizes(&batch.Batch, beef)
		beefBytes = uint64(len(bb))
	} else if len(newVouts) > 0 {
		var err error
		if beefBytes, err = s.recordCharge(&record{TxidHex: txid.String()}); err != nil {
			return err
		}
	}
	// A transaction is charged one BEEF per topic however many outputs it
	// admits: each new output takes an equal, rounded-up share.
	var charge uint64
	if len(newVouts) > 0 {
		charge = (beefBytes + uint64(len(newVouts)) - 1) / uint64(len(newVouts))
	}
	if len(outpointsConsumed) > 0 {
		buf := make([]byte, 0, 36*len(outpointsConsumed))
		for _, op := range outpointsConsumed {
			if op == nil {
				return errors.New("storage: nil outpoint in outpointsConsumed")
			}
			buf = append(buf, op.Bytes()...)
		}
		batch.Put(txConsumedKey(txid), buf)
	}
	if len(ancillaryTxids) > 0 {
		buf := make([]byte, 0, 32*len(ancillaryTxids))
		for _, hash := range ancillaryTxids {
			if hash == nil {
				return errors.New("storage: nil hash in ancillaryTxids")
			}
			buf = append(buf, hash.CloneBytes()...)
		}
		batch.Put(ancillaryKey(txid), buf)
	}

	score := float64(s.now().Unix())
	for _, vout := range newVouts {
		op := &transaction.Outpoint{Txid: *txid, Index: vout}
		rec := &record{
			TxidHex: txid.String(), Index: vout, Topic: topic, Score: score,
			MerkleState: uint8(engine.MerkleStateUnmined), Bytes: &charge, Allowance: true,
		}
		body, err := encodeRecord(rec)
		if err != nil {
			return fmt.Errorf("storage: encode record: %w", err)
		}
		batch.Put(outputKey(topic, op), body)
		batch.Put(txidIndexKey(txid, topic, vout), nil)
		putAnnotations(&batch.Batch, annotations[vout])
		batch.Put(topicIndexKey(topic, score, op), nil)
		batch.Put(merkleIndexKey(topic, uint8(engine.MerkleStateUnmined), op), nil)
		switch {
		case protected:
			batch.Put(protectedKey(topic, op), nil)
		case active:
			batch.Put(publicScoreKey(topic, score, op), nil)
		}
	}
	if err := s.addTopicSize(&batch.Batch, topic, int64(len(newVouts)), int64(charge)*int64(len(newVouts)), int64(OutputOverheadBytes(topic))*int64(len(newVouts))); err != nil {
		return err
	}
	var addedTopics []string
	if len(newVouts) != 0 {
		addedTopics = []string{topic}
		if !protected {
			if err := s.addPublicAdmissions(&batch.Batch, topic, uint64(len(newVouts))); err != nil {
				return err
			}
		}
	}
	if len(addedTopics) != 0 || beef != nil || len(outpointsConsumed) != 0 || len(ancillaryTxids) != 0 {
		if err := s.bumpTxidSequences(batch, txid, addedTopics...); err != nil {
			return err
		}
	}
	owed, err := encodeOwedRecord(ctx, outputs, outpointsConsumed)
	if err != nil {
		return err
	}
	batch.Put(appliedKey(topic, txid), nil)
	batch.Put(owedKey(topic, txid), owed)
	s.changeOwed(topic, 1)
	if s.beforeInsertWriteHook != nil {
		s.beforeInsertWriteHook()
	}
	if err := s.writeSequenceBatch(batch); err != nil {
		s.changeOwed(topic, -1)
		return fmt.Errorf("storage: write batch: %w", err)
	}
	if len(newVouts) > 0 {
		s.notifyTopicSize(topic)
		if record := s.sidecarEvents.Load(); record != nil {
			(*record)(topic, txid, newVouts)
		}
	}
	if protected && len(newVouts) > 0 {
		s.noteProtectedTopic(topic)
	}
	return nil
}

// DeleteOutput removes a record and all per-output provenance/index entries.
func (s *Storage) DeleteOutput(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if outpoint == nil {
		return errors.New("storage: nil outpoint")
	}
	// insertMu orders this delete with publication and first-seen inserts, so
	// no writer can put a public score key from a record read before it.
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	rec, err := s.loadRecord(outpoint, &topic)
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return nil
		}
		return err
	}
	batch := new(sequenceBatch)
	batch.Delete(outputKey(topic, outpoint))
	deletedIndex := txidIndexKey(&outpoint.Txid, topic, outpoint.Index)
	batch.Delete(deletedIndex)
	iter := s.db.NewIterator(util.BytesPrefix(txidIndexPrefix(&outpoint.Txid)), nil)
	otherReference := false
	for iter.Next() {
		if !bytes.Equal(iter.Key(), deletedIndex) {
			otherReference = true
			break
		}
	}
	iterErr := iter.Error()
	iter.Release()
	if iterErr != nil {
		return fmt.Errorf("storage: scan transaction references: %w", iterErr)
	}
	if !otherReference {
		// This reference check covers stored outputs only. It does not follow
		// AncillaryTxids through LoadAncillaryBeef; no Anvil topic manager sets
		// ancillary references today.
		batch.Delete(beefKey(&outpoint.Txid))
		batch.Delete(txConsumedKey(&outpoint.Txid))
		batch.Delete(ancillaryKey(&outpoint.Txid))
		// Keep gnsz3: child transactions' BEEFs can share this node metadata.
	}
	if !rec.Spent {
		batch.Delete(topicIndexKey(topic, rec.Score, outpoint))
	}
	batch.Delete(publicScoreKey(topic, rec.Score, outpoint))
	batch.Delete(protectedKey(topic, outpoint))
	batch.Delete(merkleIndexKey(topic, rec.MerkleState, outpoint))
	if _, counted, err := s.TopicStoredSize(topic); err != nil {
		return err
	} else if counted {
		charge, err := s.recordCharge(rec)
		if err != nil {
			return err
		}
		if err := s.addTopicSize(&batch.Batch, topic, -1, -int64(charge), -int64(rec.overhead())); err != nil {
			return err
		}
	}
	if err := s.clearConsumers(&batch.Batch, topic, outpoint); err != nil {
		return err
	}
	if err := s.bumpTxidSequences(batch, &outpoint.Txid, topic); err != nil {
		return err
	}
	if err := s.writeSequenceBatch(batch); err != nil {
		return fmt.Errorf("storage: delete batch: %w", err)
	}
	s.notifyTopicSize(topic)
	return nil
}

// MarkUTXOsAsSpent atomically updates each record and removes both unspent
// score entries. Protected markers remain for the lifetime of the record.
func (s *Storage) MarkUTXOsAsSpent(ctx context.Context, outpoints []*transaction.Outpoint, topic string, spendTxid *chainhash.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.insertMu.Lock()
	defer s.insertMu.Unlock()
	if err := s.checkAppliedFence(topic, spendTxid); err != nil {
		return err
	}
	for _, op := range outpoints {
		if op == nil {
			continue
		}
		if err := s.markSpent(op, topic, spendTxid); err != nil {
			return err
		}
	}
	return nil
}

// markSpent runs with insertMu held, so publication cannot repair a public
// score key from a record read before this spend.
func (s *Storage) markSpent(op *transaction.Outpoint, topic string, spendTxid *chainhash.Hash) error {
	rec, err := s.loadRecord(op, &topic)
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return nil
		}
		return err
	}
	if rec.Spent {
		return nil
	}
	rec.Spent = true
	rec.SpendingTxid = spendTxid
	body, err := encodeRecord(rec)
	if err != nil {
		return fmt.Errorf("storage: encode record: %w", err)
	}
	batch := new(sequenceBatch)
	batch.Put(outputKey(topic, op), body)
	batch.Delete(topicIndexKey(topic, rec.Score, op))
	batch.Delete(publicScoreKey(topic, rec.Score, op))
	if err := s.annotateSpend(&batch.Batch, topic, op); err != nil {
		return err
	}
	if err := s.bumpTxidSequences(batch, &op.Txid, topic); err != nil {
		return err
	}
	if err := s.writeSequenceBatch(batch); err != nil {
		return fmt.Errorf("storage: mark spent: %w", err)
	}
	return nil
}
