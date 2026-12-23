package certgate

import (
	"context"
	"errors"
	"time"
)

// Admitted reports whether identity has any current verified certificate.
// Expired entries are rechecked before they are used again. It reads only
// identity's own entries (byIdentity), never the whole cache. A private-home
// pin keeps its admission current through a revocation check that cannot be
// made (strict mode), so the claim it protects stands.
func (g *Gate) Admitted(ctx context.Context, identity string) bool {
	return g.admitted(ctx, identity, true)
}

type dueAdmission struct {
	key cacheKey
	adm admission
}

// admitted is Admitted. With pins false (AdmissionState, the paid-route
// decision) an admission a pin holds without a check is due for one, and a
// check that cannot be made leaves it pinned but not current: the identity
// is recorded unchecked. An admission of an outpoint in the revocation
// record never counts, for any identity.
func (g *Gate) admitted(ctx context.Context, identity string, pins bool) bool {
	g.mu.Lock()
	var due []dueAdmission
	now := g.now()
	for key := range g.byIdentity[identity] {
		adm := g.cache[key]
		if g.revokedLocked(adm.outpoint) {
			continue
		}
		if adm.outpoint == "" || (now.Before(adm.expires) && (pins || !adm.unchecked)) {
			g.mu.Unlock()
			return true
		}
		due = append(due, dueAdmission{key, adm})
	}
	g.mu.Unlock()
	for _, item := range due {
		if g.recheckAdmission(ctx, identity, item, now, pins) {
			return true
		}
	}
	return false
}

// recheckAdmission makes the revocation check of one due admission and
// reports whether it is current after it.
func (g *Gate) recheckAdmission(ctx context.Context, identity string, item dueAdmission, now time.Time, pins bool) bool {
	spent, since, err := g.check(ctx, item.adm.outpoint)
	if err != nil {
		g.noteCheckError(err)
		if !g.strict {
			return g.rememberSince(item.key, item.adm.outpoint, now.Add(min(g.recheck, lazyRetry)), admit{since: since}) == nil
		}
		if g.reschedulePinned(item.key, item.adm, now.Add(lazyRetry)) {
			if pins {
				return true
			}
		} else {
			g.forget(item.key)
		}
		g.noteOutcome(identity, AdmissionUnchecked, item.key, true)
		return false
	}
	if spent {
		g.revokeFound(item.adm.outpoint)
		return false
	}
	// rememberSince refuses an outpoint recorded revoked since this check
	// started.
	err = g.rememberSince(item.key, item.adm.outpoint, now.Add(g.recheck), admit{since: since})
	if errors.Is(err, ErrRevoked) {
		g.noteOutcome(identity, AdmissionRevoked, item.key, false)
	}
	return err == nil
}

// revokes reports whether a recorded refusal is a revocation of outpoint.
func revokes(item outcome, outpoint string) bool {
	return item.state == AdmissionRevoked && outpoint != "" && item.key.outpoint == outpoint
}

func (g *Gate) dropOutcomeLocked(identity string) {
	if element := g.outcomes[identity]; element != nil {
		g.outcomeOrder.Remove(element)
		delete(g.outcomes, identity)
	}
}
