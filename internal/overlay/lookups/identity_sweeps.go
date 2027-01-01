package lookups

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// RunIdentitySweeps runs during exclusive boot after a successful evidence pass.
func (s *IdentityLookupService) RunIdentitySweeps(ctx context.Context) {
	if !s.IdentityEvidenceReady() {
		return
	}
	var counts health.IdentitySweepCounts
	for _, prefix := range []string{identityReversePrefix, identityKeyIndexPrefix, identityCertIndexPrefix, identityItemPrefix} {
		iter := s.db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
		for ctx.Err() == nil && iter.Next() {
			counts.Examined++
			removed, err := s.writer.sweepIdentityKey(ctx, prefix, string(iter.Key()))
			switch {
			case err != nil && ctx.Err() == nil:
				counts.Transient++
			case removed:
				counts.Removed++
			}
		}
		if iter.Error() != nil {
			counts.Transient++
		}
		iter.Release()
	}
	s.evidencePass.sweeps.Store(&counts)
}

func (w *identityWriter) sweepIdentityKey(ctx context.Context, prefix, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	suffix, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return false, nil
	}
	if prefix == identityKeyIndexPrefix || prefix == identityCertIndexPrefix {
		_, suffix, ok = strings.Cut(suffix, ":")
		if !ok {
			return false, nil
		}
	}
	op, ok := decodeItemKeyOutpoint([]byte(suffix), "")
	if !ok {
		return false, nil
	}
	suffix = identityEvidenceSuffix(op.Txid, op.Index)
	rev, err := w.captureRevision()
	if err != nil {
		return false, err
	}
	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()

	if prefix != identityReversePrefix {
		marked, removed, err := w.sweepMarkedIdentityV1(op, key, rev)
		if err != nil || marked || prefix == identityItemPrefix {
			return removed, err
		}
		return w.deleteStaleIdentityV1Row(op, key, rev)
	}
	if key != identityReversePrefix+suffix {
		return false, nil
	}
	row, err := w.get(key)
	if err != nil || row == nil {
		return false, err
	}
	item, err := w.get(identityItemPrefix + suffix)
	if err != nil {
		return false, err
	}
	state, err := w.store.OutputState(topics.IdentityTopicName, op)
	if err != nil && !errors.Is(err, storage.ErrUnreadableOutput) {
		return false, err
	}
	if (state == storage.OutputLive || state == storage.OutputUnknown) &&
		decodeIdentityRecord(item, suffix).kind != identityRecordUnreadable {
		return false, nil
	}
	var tombstone *identityTombstone
	if state == storage.OutputSpent {
		tombstone = &identityTombstone{At: time.Now().Unix()}
	}
	// Removal validates the reverse list and rebuilds the keys from a readable
	// item if that list is corrupt. The non-eviction path preserves evidence.
	err = w.removeLocked(op, tombstone, rev, false)
	return err == nil, err
}
