package lookups

import (
	"context"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/overlay/health"
)

type identityEvidenceLatch struct {
	outcome atomic.Pointer[health.IdentityEvidenceStatus]
	sweeps  atomic.Pointer[health.IdentitySweepCounts]
}

// RunIdentityEvidencePass reconciles evidence during exclusive daemon boot.
// The caller must run it before making the engine available for writes.
func (s *IdentityLookupService) RunIdentityEvidencePass(ctx context.Context) error {
	s.evidencePass.outcome.Store(nil)
	s.evidencePass.sweeps.Store(nil)
	result, err := s.runEvidencePass(ctx)
	state := health.IdentityEvidenceComplete
	if err != nil {
		state = health.IdentityEvidenceFailed
	}
	s.evidencePass.outcome.Store(&health.IdentityEvidenceStatus{
		State: state, Paired: result.Paired, Promoted: result.Promoted,
		Repaired: result.Repaired, Refused: result.NotIdentity, PendingResolved: result.PendingResolved,
		Orphans: result.Orphans, SiblingsWithheld: result.SiblingsWithheld, Unkeyed: result.Unkeyed,
	})
	return err
}

// IdentityEvidenceReady reports whether this service's boot pass completed.
func (s *IdentityLookupService) IdentityEvidenceReady() bool {
	return s.IdentityEvidenceState() == health.IdentityEvidenceComplete
}

// IdentityEvidenceState reads the boot latch without querying the evidence store.
func (s *IdentityLookupService) IdentityEvidenceState() string {
	if outcome := s.evidencePass.outcome.Load(); outcome != nil {
		return outcome.State
	}
	return health.IdentityEvidenceClosed
}

// IdentityEvidenceStatus combines boot outcomes with a consistent view of
// durable unresolved and pending rows, including spends since boot.
func (s *IdentityLookupService) IdentityEvidenceStatus() health.IdentityEvidenceStatus {
	status := health.IdentityEvidenceStatus{State: health.IdentityEvidenceClosed}
	if outcome := s.evidencePass.outcome.Load(); outcome != nil {
		status = *outcome
	}
	if counts := s.evidencePass.sweeps.Load(); counts != nil {
		status.IdentitySweepCounts = *counts
	}
	status.CleanupIDsCleaned = s.cleanup.idsCleaned.Load()
	status.CleanupSiblingsWithheld = s.cleanup.siblingsWithheld.Load()
	status.CleanupTransient = s.cleanup.transient.Load()
	status.CleanupMissingRevocation = s.cleanup.missingRevocation.Load()
	status.RIDMismatch = identityRIDMismatch.Load()
	status.StrayRVO = s.writer.strayRVO.Load()
	snapshot, err := s.db.GetSnapshot()
	if err != nil {
		return status
	}
	defer snapshot.Release()
	var unresolved, permanent, pending int
	uvErr := scanPrefix(snapshot, []byte(identityUnresolvedPrefix), func(key, body []byte) error {
		if _, _, ok := parseIdentityMarkKey(string(key)); ok {
			unresolved++
			if mark, ok := decodeIdentityUnresolved(body); ok && mark.Boots >= identityPermanentBoots {
				permanent++
			}
		}
		return nil
	})
	pendingErr := scanPrefix(snapshot, []byte(identityPendingPrefix), func(key, _ []byte) error {
		op, ok := decodeItemKeyOutpoint(key, identityPendingPrefix)
		if ok && string(key) == identityPendingPrefix+identityEvidenceSuffix(op.Txid, op.Index) {
			pending++
		}
		return nil
	})
	if uvErr == nil && pendingErr == nil {
		status.Unresolved, status.PermanentlyUnresolved, status.Pending = unresolved, permanent, pending
		status.CountsReadable = true
	}
	return status
}
