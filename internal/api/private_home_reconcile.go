package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/certgate"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/netguard"
)

func (s *Server) reconcilePrivateHomeAdmissions() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	revocations, err := ReconcilePrivateHomeAdmissions(ctx, s.messagingPolicy.PrivateHomes, s.certificateGate.Gate)
	if err != nil {
		s.logger.Error("private home admission reconciliation failed", "error_class", netguard.ErrorClass(err))
	}
	if s.gossipMgr != nil {
		for _, revocation := range revocations {
			s.gossipMgr.BroadcastHomeRevoke(revocation.Member, revocation.BeforeIssuedAt)
		}
	}
}

// ReconcilePrivateHomeAdmissions restores certificate watches and revokes a
// binding whose certificate is verifiably revoked (certgate.ErrRevoked) or
// that cannot be rebuilt at all. A binding whose revocation check could not
// be made right now (certgate.ErrRestoredUnchecked: every provider failing,
// or ctx ending) is kept, restored with a short recheck, and reported in
// the returned error, never revoked. Call it before mesh startup so a stale
// persisted claim cannot be synchronized first.
func ReconcilePrivateHomeAdmissions(ctx context.Context, registry *messaging.PrivateHomeStore, gate *certgate.Gate) ([]messaging.PrivateHomeRevocation, error) {
	if registry == nil || gate == nil {
		return nil, nil
	}
	admissions, err := registry.Admissions()
	if err != nil {
		return nil, err
	}
	var revocations []messaging.PrivateHomeRevocation
	var failures []error
	unchecked, firstUnchecked := 0, error(nil)
	for _, admission := range admissions {
		claim, current, readErr := registry.Current(admission.Member)
		if readErr != nil {
			failures = append(failures, readErr)
			continue
		}
		if !current || claim.IssuedAt != admission.IssuedAt {
			if deleteErr := registry.DeleteAdmission(admission.Member); deleteErr != nil {
				failures = append(failures, deleteErr)
			}
			continue
		}
		restoreErr := gate.RestoreAdmission(ctx, admission.Member, admission.Outpoint)
		if restoreErr == nil {
			continue
		}
		if errors.Is(restoreErr, certgate.ErrRestoredUnchecked) {
			if unchecked++; firstUnchecked == nil {
				firstUnchecked = restoreErr
			}
			continue
		}
		if !errors.Is(restoreErr, certgate.ErrRevoked) {
			failures = append(failures, restoreErr)
		}
		before, changed, revokeErr := registry.RevokeMember(admission.Member)
		if revokeErr != nil {
			failures = append(failures, revokeErr)
			continue
		}
		if changed {
			revocations = append(revocations, messaging.PrivateHomeRevocation{
				Member: admission.Member, BeforeIssuedAt: before,
			})
		}
	}
	if unchecked > 0 {
		failures = append(failures, fmt.Errorf("%d private home admissions restored without a revocation check, each due for another within a minute; first: %w", unchecked, firstUnchecked))
	}
	return revocations, errors.Join(failures...)
}
