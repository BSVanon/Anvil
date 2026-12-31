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
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case pending != nil && (id != "" || refused):
		return w.commitResolvedSpend(rev, batch, op, id, at, false)
	case revoked != nil:
		return w.commitWithEvidenceCleanup(rev, batch, op, true)
	default:
		if err := w.commit(rev, batch); err != nil {
			return err
		}
		if pending != nil {
			identitySpendUnresolved.Add(1)
		}
		return nil
	}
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
// is needed. Boot resumes there. The spend callback hands it to the worker.
func (w *identityWriter) appendRevokedSiblings(ctx context.Context, batch *leveldb.Batch, id, spentSuffix string, start []byte, liveOnly bool) ([]byte, int, error) {
	prefix := identityRVOKey(id, "")
	iter := w.db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer iter.Release()
	withheld := 0
	valid := iter.First()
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
		if liveOnly {
			state, err := w.store.OutputState(topics.IdentityTopicName, op)
			if err != nil && !errors.Is(err, storage.ErrUnreadableOutput) {
				return nil, 0, err
			}
			if state != storage.OutputLive {
				continue
			}
		}
		code, _, err := w.readWithheld(suffix)
		if err != nil {
			return nil, 0, err
		}
		if code == identityRevelationRevoked {
			continue
		}
		if withheld == identitySpendSiblingLimit {
			return append([]byte(nil), iter.Key()...), withheld, storage.WrapReadError(iter.Error())
		}
		if err := w.appendWithhold(batch, op, identityRevelationRevoked, false); err != nil {
			return nil, 0, err
		}
		withheld++
	}
	return nil, withheld, storage.WrapReadError(iter.Error())
}
