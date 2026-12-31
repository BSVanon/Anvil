package lookups

import (
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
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
		id, refused, err = w.resolvePendingIdentitySpend(ctx, op)
	} else {
		id, err = pairedIdentityRID(suffix, w.get)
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
		if err := w.appendRevokedSiblings(ctx, batch, id, suffix); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case pending != nil && (id != "" || refused):
		return w.commitResolvedSpend(rev, batch, op, id, at)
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
func (w *identityWriter) commitResolvedSpend(rev storage.TopicRevision, batch *leveldb.Batch, op *transaction.Outpoint, id string, at int64) error {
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
			body, err := identityRevelationTombstone(op, at)
			if err != nil {
				return err
			}
			batch.Put([]byte(identityGonePrefix+id), body)
		}
		deleteIdentityEvidence(batch, suffix, id)
	}
	batch.Delete([]byte(identityPendingPrefix + suffix))
	return w.commitRevision(rev, batch)
}

func (w *identityWriter) appendRevokedSiblings(ctx context.Context, batch *leveldb.Batch, id, spentSuffix string) error {
	prefix := identityRVOKey(id, "")
	iter := w.db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer iter.Release()
	withheld := 0
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		suffix := string(iter.Key()[len(prefix):])
		if suffix == spentSuffix {
			continue
		}
		op, ok := decodeItemKeyOutpoint(iter.Key(), prefix)
		if !ok || identityEvidenceSuffix(op.Txid, op.Index) != suffix {
			continue
		}
		code, _, err := w.readWithheld(suffix)
		if err != nil {
			return err
		}
		if code == identityRevelationRevoked {
			continue
		}
		if withheld == identitySpendSiblingLimit {
			batch.Put([]byte(identityDirtyPrefix+id), nil)
			break
		}
		if err := w.appendWithhold(batch, op, identityRevelationRevoked, false); err != nil {
			return err
		}
		withheld++
	}
	return storage.WrapReadError(iter.Error())
}
