package lookups

import (
	"context"
	"errors"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const identitySpendSiblingLimit = 64

// cleanupSpend runs under the writer. Resolve pending evidence and commit it
// together with cleanup so a failed write leaves the callback retryable.
func (w *identityWriter) cleanupSpend(ctx context.Context, op *transaction.Outpoint, at int64, rev storage.TopicRevision) error {
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	pending, err := w.get(identityPendingPrefix + suffix)
	if err != nil {
		return err
	}
	var id string
	var refused bool
	if pending != nil {
		id, refused, err = w.resolvePendingIdentitySpend(ctx, op, nil)
	} else {
		id, _, err = pairedIdentityRID(suffix, w.get)
	}
	if err != nil {
		return err
	}
	batch := new(leveldb.Batch)
	if err := w.appendRemoval(batch, op, &identityTombstone{At: at}); err != nil {
		return err
	}
	if refused {
		if err := w.appendWithhold(batch, op, identityNotIdentity, false); err != nil {
			return err
		}
	}

	var revoked []byte
	var dirty bool
	if id != "" && pending == nil {
		revoked, err = w.get(identityGonePrefix + id)
		if err != nil {
			return err
		}
	}
	if id != "" && (pending != nil || revoked != nil) {
		next, _, err := w.appendRevokedSiblings(ctx, batch, id, suffix, nil, false)
		if err != nil {
			return err
		}
		if next != nil {
			batch.Put([]byte(identityDirtyPrefix+id), nil)
			dirty = true
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case pending != nil && (id != "" || refused):
		err = w.commitResolvedSpend(rev, batch, op, id, at, false)
	case revoked != nil:
		err = w.commitWithEvidenceCleanup(rev, batch, op, true)
	default:
		err = w.commit(rev, batch)
		if err == nil && pending != nil {
			identitySpendUnresolved.Add(1)
		}
	}
	if err == nil && dirty {
		w.signalIdentityCleanup()
	}
	return err
}

// commitResolvedSpend extends a guarded batch only for one resolved pending
// outpoint. The storage revision fences concurrent insert-once spend annotators.
func (w *identityWriter) commitResolvedSpend(rev storage.TopicRevision, batch *leveldb.Batch, op *transaction.Outpoint, id string, at int64, keepPair bool) error {
	if err := guardIdentityEvidence(batch); err != nil {
		return err
	}
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	if id != "" {
		existing, err := w.get(identityGonePrefix + id)
		if err != nil {
			return err
		}
		if existing == nil {
			if err := appendRevelationTombstone(batch, op, id, at); err != nil {
				return err
			}
		}
		if !keepPair {
			deleteIdentityEvidence(batch, suffix, id)
		}
	}
	batch.Delete([]byte(identityPendingPrefix + suffix))
	return w.commitRevision(rev, batch)
}

// appendRevokedSiblings returns the first unprocessed key when another batch
// is needed. A nil batch only finds the first sibling that needs withholding.
func (w *identityWriter) appendRevokedSiblings(ctx context.Context, batch *leveldb.Batch, id, spentSuffix string, start []byte, liveOnly bool) ([]byte, int, error) {
	prefix := identityRVOKey(id, "")
	iter := w.db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer iter.Release()
	withheld := 0
	valid := iter.First()
	if batch == nil && valid && w.beforeCleanupVerify != nil {
		w.beforeCleanupVerify()
	}
	if start != nil {
		valid = iter.Seek(start)
	}
	for ; valid; valid = iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		suffix := string(iter.Key()[len(prefix):])
		if suffix == spentSuffix {
			continue
		}
		op, ok := decodeItemKeyOutpoint(iter.Key(), prefix)
		if !ok || identityEvidenceSuffix(op.Txid, op.Index) != suffix {
			continue
		}
		target := batch
		if withheld == identitySpendSiblingLimit {
			target = nil
		}
		needed, err := w.appendRevokedSibling(target, op, id, suffix, liveOnly, batch != nil)
		if err != nil {
			return nil, 0, err
		}
		if !needed {
			continue
		}
		if target == nil {
			return append([]byte(nil), iter.Key()...), withheld, storage.WrapReadError(iter.Error())
		}
		withheld++
	}
	return nil, withheld, storage.WrapReadError(iter.Error())
}

// appendRevokedSibling is shared by spend, boot and the runtime worker.
func (w *identityWriter) appendRevokedSibling(batch *leveldb.Batch, op *transaction.Outpoint, id, suffix string, liveOnly, countStray bool) (bool, error) {
	matches, err := w.matchesIdentitySibling(id, suffix, countStray)
	if err != nil || !matches {
		return false, err
	}
	code, _, err := w.readWithheld(suffix)
	if err != nil || code == identityRevelationRevoked {
		return false, err
	}
	if liveOnly {
		state, err := w.store.OutputState(topics.IdentityTopicName, op)
		if errors.Is(err, storage.ErrUnreadableOutput) {
			return false, nil
		}
		if err != nil || state != storage.OutputLive {
			return false, err
		}
	}
	if batch == nil {
		return true, nil
	}
	return true, w.appendWithhold(batch, op, identityRevelationRevoked, false)
}

// matchesIdentitySibling enforces the paired evidence rule in design R6-4.
// Counting is disabled for the final read-only check, which re-walks the id.
func (w *identityWriter) matchesIdentitySibling(id, suffix string, countStray bool) (bool, error) {
	paired, _, err := readPairedIdentityRID(suffix, w.get)
	if err == nil && paired != id && countStray {
		w.strayRVO.Add(1)
	}
	return paired == id, err
}

// clearDirtyIdentity checks from the first sibling to catch rows behind the
// cursor. The commit fences storage changes since the capture before the walk.
func (w *identityWriter) clearDirtyIdentity(ctx context.Context, id string, rev storage.TopicRevision) ([]byte, bool, error) {
	if !isIdentityHex(id, 64) {
		return nil, false, errIdentityWriterRecord
	}
	next, _, err := w.appendRevokedSiblings(ctx, nil, id, "", nil, true)
	if err != nil {
		return nil, false, err
	}
	if next != nil {
		return next, false, errIdentityDirtySiblingsRemain
	}

	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	key := identityDirtyPrefix + id
	body, err := w.get(key)
	if err != nil || body == nil {
		return nil, false, err
	}
	if err := w.requireDirtyRevocation(id); err != nil {
		return nil, false, err
	}
	batch := new(leveldb.Batch)
	batch.Delete([]byte(key))
	err = w.commit(rev, batch)
	return nil, err == nil, err
}
