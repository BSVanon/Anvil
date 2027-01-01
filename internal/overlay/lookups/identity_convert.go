package lookups

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/passlife"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const identityConvertedKey = identityPrefix + "converted"

// Earlier released rules that can authorize clearance. v3.11.0 has none.
// Before adding a version, migrate existing eligible negatives and write nc
// for new ones. Evidence reconciliation must pair newly conforming outputs
// before clearance, and the replay and tombstone fences must stay in place.
var earlierReleasedIdentityRules = []int{}

type identityConversionMarker struct {
	Rules int   `json:"rules"`
	At    int64 `json:"at"`
}

type identityConversion struct {
	outcome         atomic.Pointer[identityConversionPass]
	converted       atomic.Bool
	life            passlife.Lifecycle
	markerDir       string
	markerCleared   func()
	readTransaction func(*chainhash.Hash) (*transaction.Transaction, error)
}

type identityConversionPass struct {
	markerRules, converted, indexed, rewritten, cleared, clearRefused int
	removed, unreadable, unpaired, transient, conflicts, writeRefused int
	withheld                                                          map[identityWithholdCode]int
	running, complete                                                 bool
}

func (s *IdentityLookupService) checkIdentityConversion() error {
	if s.IdentityEvidenceReady() && s.conversion.converted.Load() {
		return nil
	}
	return errIdentityEvidenceUnavailable
}

// RunIdentityConversion runs after evidence reconciliation and sweeps, in the
// exclusive boot window. It leaves lookup selection closed on failure.
func (s *IdentityLookupService) RunIdentityConversion(ctx context.Context) error {
	return s.runIdentityConversion(ctx, topics.CheckIdentityOutput)
}

func (s *IdentityLookupService) runIdentityConversion(ctx context.Context, check func(context.Context, *transaction.Transaction, uint32) (*topics.CheckedIdentity, topics.Verdict)) error {
	epoch := s.conversion.life.Snapshot().Epoch
	if err := s.runIdentityPass(ctx, check, epoch, false); err != nil {
		return err
	}
	if s.writer.store.BeginCompletionClaim(topics.IdentityTopicName)() {
		return s.publishIdentityEpoch(ctx, epoch)
	}
	return nil
}

func (s *IdentityLookupService) runIdentityPass(ctx context.Context, check func(context.Context, *transaction.Transaction, uint32) (*topics.CheckedIdentity, topics.Verdict), epoch uint64, runtime bool) error {
	if err := s.checkIdentityEvidence(); err != nil {
		return err
	}
	if !runtime {
		s.conversion.outcome.Store(&identityConversionPass{running: true})
	}
	w := s.writer
	pass := identityConversionPass{withheld: make(map[identityWithholdCode]int)}
	defer func() { s.conversion.outcome.Store(&pass) }()

	raw, err := w.get(identityConvertedKey)
	if err != nil {
		pass.transient++
		return err
	}
	rules, validMarker := identityMarkerRules(raw)
	pass.markerRules = rules
	first := raw == nil
	converting := !validMarker || rules != identityRecordRules
	clearance := validMarker && rules > 0 && rules != identityRecordRules && slices.Contains(earlierReleasedIdentityRules, rules)
	if converting {
		s.conversion.converted.Store(false)
	} else if !s.conversion.converted.Load() {
		// An existing marker permits selection while this pass verifies the index.
		if err := s.conversion.life.Commit(ctx, epoch, func() error {
			s.conversion.converted.Store(true)
			return nil
		}); err != nil {
			return err
		}
	}

	var firstErr error
	recordError := func(err error) {
		if err == nil {
			return
		}
		switch {
		case errors.Is(err, storage.ErrUnreadableOutput):
			pass.unreadable++
			return
		case errors.As(err, new(*identityRevisionConflict)):
			pass.conflicts++
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, errIdentityAdmissionTransient):
			// Interruption leaves the pass incomplete without marking a storage failure.
		default:
			pass.transient++
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	recordScanError := func(err error) error {
		if errors.As(err, new(*identityRevisionConflict)) {
			return err
		}
		recordError(err)
		return nil
	}
	if sweeps := s.evidencePass.sweeps.Load(); sweeps != nil && sweeps.Transient != 0 {
		if runtime {
			s.RunIdentitySweeps(ctx)
			sweeps = s.evidencePass.sweeps.Load()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if sweeps.Transient != 0 {
			pass.transient += sweeps.Transient
			return storage.ErrRead
		}
	}
	recordError(scanPrefix(w.db, []byte(identityItemPrefix), func(key, _ []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		removed, err := w.convertRemove(ctx, key)
		if removed {
			pass.removed++
		}
		return recordScanError(err)
	}))
	if pass.conflicts != 0 {
		return firstErr
	}

	// An exact record only needs its derived id when a revelation tombstone
	// could apply. A record undergoing a full check always derives its id.
	revoked := w.db.NewIterator(util.BytesPrefix([]byte(identityGonePrefix)), nil)
	hasRevocations := revoked.Next()
	recordError(storage.WrapReadError(revoked.Error()))
	revoked.Release()
	if ctx.Err() == nil {
		recordError(w.store.ScanTopicPrimaries(ctx, topics.IdentityTopicName, func(row storage.TopicPrimary) error {
			if row.Outcome == storage.TopicPrimaryReadFailed {
				recordError(storage.ErrRead)
				return nil
			}
			if runtime && row.Outpoint != nil {
				// The scan read the row before this record's revision was captured.
				record, err := s.verifyIdentityPrimary(ctx, row.Outpoint, first, clearance, hasRevocations, check)
				pass.count(record, err)
				return recordScanError(err)
			}
			switch row.Outcome {
			case storage.TopicPrimarySpent:
			case storage.TopicPrimaryLive:
				rev, err := w.captureRevision()
				if err == nil {
					var record identityPassRecord
					record, err = w.convertPrimary(ctx, row, rev, first, clearance, hasRevocations, check)
					pass.count(record, err)
				}
				return recordScanError(err)
			default:
				pass.unreadable++
			}
			return nil
		}))
	}
	if firstErr == nil {
		recordError(ctx.Err())
	}
	if firstErr == nil {
		recordError(s.conversion.life.Commit(ctx, epoch, func() error {
			if converting {
				if err := w.commitIdentityConversion(ctx); err != nil {
					return err
				}
				pass.markerRules = identityRecordRules
				s.conversion.converted.Store(true)
			}
			pass.complete = true
			return nil
		}))
	}
	return firstErr
}

func identityMarkerRules(body []byte) (int, bool) {
	var marker identityConversionMarker
	members, ok := identityJSONMembers(body)
	if !ok || len(members) != 2 ||
		!readIdentityMember(members["rules"], &marker.Rules) || marker.Rules < 0 ||
		!readIdentityMember(members["at"], &marker.At) || marker.At < 0 {
		return 0, false
	}
	return marker.Rules, true
}

func (w *identityWriter) convertRemove(ctx context.Context, key []byte) (bool, error) {
	op, ok := decodeItemKeyOutpoint(key, identityItemPrefix)
	if !ok || string(key) != identityItemPrefix+identityEvidenceSuffix(op.Txid, op.Index) {
		return false, nil
	}
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	removed := false
	err := w.applyCleanupChange(ctx, func(rev storage.TopicRevision) error {
		body, err := w.get(identityItemPrefix + suffix)
		if err != nil || decodeIdentityRecord(body, suffix).kind != identityRecordV1Kind {
			return err
		}
		state, err := w.store.OutputState(topics.IdentityTopicName, op)
		if errors.Is(err, storage.ErrUnreadableOutput) {
			return nil
		}
		if err != nil || (state != storage.OutputSpent && state != storage.OutputAbsent) {
			return err
		}
		lookupIndexMu.Lock()
		defer lookupIndexMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		body, err = w.get(identityItemPrefix + suffix)
		if err != nil || decodeIdentityRecord(body, suffix).kind != identityRecordV1Kind {
			return err
		}
		reverse, err := w.get(identityReversePrefix + suffix)
		if err != nil || reverse != nil {
			return err
		}
		var tombstone *identityTombstone
		if state == storage.OutputSpent {
			tombstone = &identityTombstone{At: time.Now().Unix()}
		}
		err = w.removeLocked(op, tombstone, rev, false)
		removed = err == nil
		return err
	})
	return removed, err
}

func (w *identityWriter) convertPrimary(ctx context.Context, row storage.TopicPrimary, rev storage.TopicRevision,
	first, clearance, hasRevocations bool, check func(context.Context, *transaction.Transaction, uint32) (*topics.CheckedIdentity, topics.Verdict)) (identityPassRecord, error) {
	op := row.Outpoint
	suffix := identityEvidenceSuffix(op.Txid, op.Index)
	// The caller established liveness for this revision. Read provenance
	// before taking the index lock and reuse it for both checks and writes.
	protected, err := w.store.IsOutputProtected(topics.IdentityTopicName, op)
	if err != nil {
		return identityPassRecord{}, err
	}
	var id string
	if hasRevocations {
		id = identityOutputRevelationID(row.Transaction, op.Index)
	}
	lookupIndexMu.Lock()
	err = ctx.Err()
	if err == nil {
		err = w.commitRevision(rev, new(leveldb.Batch))
	}
	var checkNeeded bool
	var record identityPassRecord
	if err == nil {
		checkNeeded, record, err = w.prepareIdentityConversion(ctx, op, suffix, id, rev, clearance, protected)
	}
	lookupIndexMu.Unlock()
	if err != nil || !checkNeeded {
		return record, err
	}

	checked, verdict := check(ctx, row.Transaction, op.Index)
	if !hasRevocations {
		id = identityOutputRevelationID(row.Transaction, op.Index)
	}
	if err := ctx.Err(); err != nil {
		return identityPassRecord{}, err
	}
	if verdict.Kind == topics.Transient {
		return identityPassRecord{}, errIdentityAdmissionTransient
	}

	lookupIndexMu.Lock()
	defer lookupIndexMu.Unlock()
	if err := ctx.Err(); err != nil {
		return identityPassRecord{}, err
	}
	if err := w.commitRevision(rev, new(leveldb.Batch)); err != nil {
		return identityPassRecord{}, err
	}
	return w.finishIdentityConversion(ctx, op, suffix, id, rev, checked, verdict, first, clearance, protected)
}

// IdentityIndexStatus reports the last pass and counts durable marks in one snapshot.
func (s *IdentityLookupService) IdentityIndexStatus() health.IdentityIndexStatus {
	state := s.conversion.life.Snapshot()
	status := health.IdentityIndexStatus{State: s.identityIndexState(state), Outcome: "not_run"}
	if at := state.RetryAt; !at.IsZero() {
		status.NextRetrySeconds = int(max(0, (time.Until(at)+time.Second-1)/time.Second))
	}
	pass := s.conversion.outcome.Load()
	if pass != nil && !pass.running {
		status.Outcome = "incomplete"
		if pass.complete {
			status.Outcome = "complete"
		}
		status.Rules, status.Converted, status.Indexed, status.Rewritten = pass.markerRules, pass.converted, pass.indexed, pass.rewritten
		status.Cleared, status.ClearRefused, status.Removed = pass.cleared, pass.clearRefused, pass.removed
		status.Unreadable, status.Unpaired, status.Transient, status.Conflicts = pass.unreadable, pass.unpaired, pass.transient, pass.conflicts
		status.WriteRefused = pass.writeRefused
		status.ReplayWithheld, status.RevokedWithheld = pass.withheld[identityReplayedAfterSpend], pass.withheld[identityRevelationRevoked]
		status.NotIdentity, status.Refused = pass.withheld[identityNotIdentity], pass.withheld[identityRefused]
	}
	view, err := s.db.GetSnapshot()
	if err != nil {
		return status
	}
	defer view.Release()
	for _, mark := range []struct {
		prefix string
		count  *int
	}{
		{identityTombstonePrefix, &status.Gone}, {identityGonePrefix, &status.Revocations}, {identityWithheldPrefix, &status.Withheld},
	} {
		if err := scanPrefix(view, []byte(mark.prefix), func(_, _ []byte) error {
			(*mark.count)++
			return nil
		}); err != nil {
			return status
		}
	}
	status.CountsReadable = true
	return status
}
