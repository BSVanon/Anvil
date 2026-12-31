package lookups

import (
	"errors"
	"strings"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

type identityWithholdCode string

const (
	identityReplayedAfterSpend identityWithholdCode = "replayed_after_spend"
	identityRevelationRevoked  identityWithholdCode = "revelation_revoked"
	identityNotIdentity        identityWithholdCode = "not_identity"
	identityRefused            identityWithholdCode = "refused"
)

var (
	errIdentityWithholdCode = errors.New("invalid identity withholding code")
	errIdentityTombstone    = errors.New("invalid identity tombstone time")
)

type identityWithheldMark struct {
	Code identityWithholdCode `json:"code"`
}

type identityTombstone struct {
	At int64 `json:"at"`
}

func (w *identityWriter) withhold(op *transaction.Outpoint, code identityWithholdCode, alsoNotCurrent bool, rev storage.TopicRevision) error {
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	return w.withholdLocked(op, code, alsoNotCurrent, rev)
}

func (w *identityWriter) withholdLocked(op *transaction.Outpoint, code identityWithholdCode, alsoNotCurrent bool, rev storage.TopicRevision) error {
	batch := new(leveldb.Batch)
	if err := w.appendWithhold(batch, op, code, alsoNotCurrent); err != nil {
		return err
	}
	return w.commit(rev, batch)
}

func (w *identityWriter) appendWithhold(batch *leveldb.Batch, op *transaction.Outpoint, code identityWithholdCode, alsoNotCurrent bool) error {
	if op == nil {
		return errIdentityOrderKey
	}
	if !code.valid() {
		return errIdentityWithholdCode
	}
	body, err := marshalIdentityJSON(identityWithheldMark{Code: code})
	if err != nil {
		return err
	}

	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	if err := w.deleteServingRows(batch, op, suffix); err != nil {
		return err
	}
	batch.Put([]byte(identityWithheldPrefix+suffix), body)
	if alsoNotCurrent {
		batch.Put([]byte(identityNotCurrentPrefix+suffix), nil)
	}
	return nil
}

func (w *identityWriter) clear(op *transaction.Outpoint, rec identityRecordV2, rev storage.TopicRevision) error {
	return w.writeRecord(op, rec, rev, false, true)
}

func (w *identityWriter) remove(op *transaction.Outpoint, tombstone *identityTombstone, rev storage.TopicRevision, evict bool) error {
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	return w.removeLocked(op, tombstone, rev, evict)
}

func (w *identityWriter) removeLocked(op *transaction.Outpoint, tombstone *identityTombstone, rev storage.TopicRevision, evict bool) error {
	batch := new(leveldb.Batch)
	if err := w.appendRemoval(batch, op, tombstone); err != nil {
		return err
	}
	if evict {
		return w.commitWithEvidenceCleanup(rev, batch, op, false)
	}
	return w.commit(rev, batch)
}

func (w *identityWriter) appendRemoval(batch *leveldb.Batch, op *transaction.Outpoint, tombstone *identityTombstone) error {
	if op == nil {
		return errIdentityOrderKey
	}
	if tombstone != nil && tombstone.At < 0 {
		return errIdentityTombstone
	}

	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	if err := w.deleteServingRows(batch, op, suffix); err != nil {
		return err
	}
	if tombstone != nil {
		body, err := marshalIdentityJSON(tombstone)
		if err != nil {
			return err
		}
		batch.Put([]byte(identityTombstonePrefix+suffix), body)
	}
	return nil
}

func (w *identityWriter) deleteServingRows(batch *leveldb.Batch, op *transaction.Outpoint, suffix string) error {
	_, old, reverse, err := w.load(suffix)
	if err != nil {
		return err
	}
	keys, err := w.previousKeys(op, suffix, old, reverse)
	if err != nil {
		return err
	}
	keys[identityItemPrefix+suffix] = nil
	keys[identityReversePrefix+suffix] = nil
	for key := range keys {
		batch.Delete([]byte(key))
	}
	return nil
}

func (w *identityWriter) dropEvidence(op *transaction.Outpoint, rev storage.TopicRevision) error {
	if op == nil {
		return errIdentityOrderKey
	}
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()

	return w.commitWithEvidenceCleanup(rev, new(leveldb.Batch), op, true)
}

// appendEvidenceDeletes runs only after the rest of the batch passes the
// evidence guard. The revision check fences changes to rid by storage.
func (w *identityWriter) appendEvidenceDeletes(batch *leveldb.Batch, op *transaction.Outpoint, requireRevoked bool) (corruptRID bool, err error) {
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	ridKey := identityRIDPrefix + suffix
	rid, err := w.get(ridKey)
	if err != nil {
		return false, err
	}
	if rid == nil && !requireRevoked {
		return false, nil
	}
	id := string(rid)
	rvoKey := identityRVOKey(id, suffix)
	validRID := isIdentityHex(id, 64)
	if validRID && !requireRevoked {
		pair, err := w.get(rvoKey)
		if err != nil {
			return false, err
		}
		validRID = pair != nil
	}
	if !validRID {
		if requireRevoked {
			return false, errIdentityWriterEvidence
		}
		batch.Delete([]byte(ridKey))
		return true, w.appendOtherIdentityRVODeletes(batch, suffix, "")
	}
	if requireRevoked {
		tombstone, err := w.get(identityGonePrefix + id)
		if err != nil {
			return false, err
		}
		if tombstone == nil {
			return false, errIdentityWriterEvidence
		}
	}
	deleteIdentityEvidence(batch, suffix, id)
	return false, nil
}

func (w *identityWriter) appendOtherIdentityRVODeletes(batch *leveldb.Batch, suffix, keepID string) error {
	keep := identityRVOKey(keepID, suffix)
	return scanPrefix(w.db, []byte(identityRVOPrefix), func(key, _ []byte) error {
		if (keepID == "" || string(key) != keep) && strings.HasSuffix(string(key), ":"+suffix) {
			batch.Delete(key)
		}
		return nil
	})
}

func deleteIdentityEvidence(batch *leveldb.Batch, suffix, id string) {
	batch.Delete([]byte(identityRIDPrefix + suffix))
	batch.Delete([]byte(identityRVOKey(id, suffix)))
}
