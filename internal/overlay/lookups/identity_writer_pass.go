package lookups

import (
	"context"
	"math"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

const (
	identityUnresolvedPrefix = identityV2Prefix + "uv:"
	identityPermanentBoots   = 8
)

type identityUnresolvedMark struct {
	Boots uint64 `json:"boots"`
}

func decodeIdentityUnresolved(body []byte) (identityUnresolvedMark, bool) {
	members, ok := identityJSONMembers(body)
	var mark identityUnresolvedMark
	if !ok || len(members) != 1 || !readIdentityMember(members["boots"], &mark.Boots) || mark.Boots == 0 {
		return identityUnresolvedMark{}, false
	}
	return mark, true
}

func (w *identityWriter) commitUnresolved(rev storage.TopicRevision, suffix string) (uint64, error) {
	key := identityUnresolvedPrefix + suffix
	body, err := w.get(key)
	if err != nil {
		return 0, err
	}
	mark, _ := decodeIdentityUnresolved(body)
	batch := new(leveldb.Batch)
	if mark.Boots < math.MaxUint64 {
		mark.Boots++
		body, err := marshalIdentityJSON(mark)
		if err != nil {
			return 0, err
		}
		batch.Put([]byte(key), body)
	}
	return mark.Boots, w.commit(rev, batch)
}

func (w *identityWriter) clearPassUnresolved(rev storage.TopicRevision, suffix string) error {
	batch := new(leveldb.Batch)
	batch.Delete([]byte(identityUnresolvedPrefix + suffix))
	return w.commit(rev, batch)
}

func appendRevelationTombstone(batch *leveldb.Batch, op *transaction.Outpoint, id string, at int64) error {
	body, err := identityRevelationTombstone(op, at)
	if err != nil {
		return err
	}
	batch.Put([]byte(identityGonePrefix+id), body)
	return nil
}

// commitPassPair writes a derived pair or promotes spend evidence for a
// confirmed pair. Repairs keep the derived rvo and remove competing rows.
func (w *identityWriter) commitPassPair(rev storage.TopicRevision, op *transaction.Outpoint, id string, at int64, writePair, repair, spent bool) error {
	batch := new(leveldb.Batch)
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	if spent {
		existing, err := w.get(identityGonePrefix + id)
		if err != nil {
			return err
		}
		if existing == nil {
			if err := appendRevelationTombstone(batch, op, id, at); err != nil {
				return err
			}
		}
	}
	if writePair {
		batch.Put([]byte(identityRIDPrefix+suffix), []byte(id))
		batch.Put([]byte(identityRVOKey(id, suffix)), nil)
	}
	if repair {
		if err := w.appendOtherIdentityRVODeletes(batch, suffix, id); err != nil {
			return err
		}
	}
	// This batch is assembled here entirely from the confirmed or derived id.
	return w.commitRevision(rev, batch)
}

// commitPassRefusal extends a guarded withhold batch with deletions for one outpoint.
func (w *identityWriter) commitPassRefusal(ctx context.Context, rev storage.TopicRevision, batch *leveldb.Batch, op *transaction.Outpoint, pending bool) error {
	if err := guardIdentityEvidence(batch); err != nil {
		return err
	}
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	id, rid, err := readPairedIdentityRID(suffix, w.get)
	if err != nil {
		return err
	}
	if id == "" {
		if rid != nil {
			batch.Delete([]byte(identityRIDPrefix + suffix))
		}
		if err := w.appendOtherIdentityRVODeletes(batch, suffix, ""); err != nil {
			return err
		}
	}
	if pending {
		batch.Delete([]byte(identityPendingPrefix + suffix))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return w.commitRevision(rev, batch)
}

// commitPassOrphan promotes the tombstone before removing the orphaned pair
// in the same batch. The caller checked the primary and the id's tombstone.
func (w *identityWriter) commitPassOrphan(rev storage.TopicRevision, op *transaction.Outpoint, id string, at int64, revoked bool) error {
	batch := new(leveldb.Batch)
	// A rollback can leave a serving index for the deleted primary, even
	// though this outpoint will no longer be in the sibling walk.
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	if err := w.appendWithhold(batch, op, identityRevelationRevoked, false); err != nil {
		return err
	}
	if err := guardIdentityEvidence(batch); err != nil {
		return err
	}
	if !revoked {
		if err := appendRevelationTombstone(batch, op, id, at); err != nil {
			return err
		}
	}
	deleteIdentityEvidence(batch, suffix, id)
	return w.commitRevision(rev, batch)
}

func (w *identityWriter) commitPassRestoredWithhold(rev storage.TopicRevision, op *transaction.Outpoint, rows []string) error {
	batch := new(leveldb.Batch)
	if err := w.appendWithhold(batch, op, identityRevelationRevoked, false); err != nil {
		return err
	}
	for _, key := range rows {
		batch.Delete([]byte(key))
	}
	return w.commit(rev, batch)
}
