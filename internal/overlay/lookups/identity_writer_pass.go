package lookups

import (
	"context"
	"math"
	"strings"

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

// sweepMarkedIdentityV1 removes rows restored by an older writer beside a mark.
// The caller holds lookupIndexMu.
func (w *identityWriter) sweepMarkedIdentityV1(op *transaction.Outpoint, key string, rev storage.TopicRevision) (marked, removed bool, err error) {
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	_, marked, err = w.readWithheld(suffix)
	if err != nil {
		return false, false, err
	}
	if !marked {
		gone, err := w.get(identityTombstonePrefix + suffix)
		if err != nil || gone == nil {
			return false, false, err
		}
	}
	itemName := identityItemPrefix + suffix
	if key != itemName && !(strings.HasPrefix(key, identityKeyIndexPrefix) || strings.HasPrefix(key, identityCertIndexPrefix)) {
		return true, false, nil
	}
	if !isIdentityServingKey(key, suffix) {
		return true, false, nil
	}
	row, err := w.get(key)
	if err != nil || row == nil {
		return true, false, err
	}
	item := row
	if key != itemName {
		item, err = w.get(itemName)
		if err != nil {
			return true, false, err
		}
	}
	batch := new(leveldb.Batch)
	if item != nil {
		batch.Delete([]byte(itemName))
	}
	if key != itemName {
		batch.Delete([]byte(key))
	}
	// A readable item lets us remove both of its v1 rows in the same batch.
	// The index sweep also finds stray rows that cannot be derived from it.
	for other := range identityV1Keys(op, decodeIdentityRecord(item, suffix)) {
		if other != key {
			batch.Delete([]byte(other))
		}
	}
	err = w.commit(rev, batch)
	return true, err == nil, err
}
