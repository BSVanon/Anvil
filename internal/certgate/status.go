package certgate

import (
	"context"
	"errors"
	"strings"
	"time"
)

// AdmissionState is one identity's certificate admission as a route that
// requires a certificate sees it.
type AdmissionState int

const (
	// AdmissionMissing: no current admission and no recorded refusal.
	AdmissionMissing AdmissionState = iota
	// AdmissionCurrent: the identity has a current admission.
	AdmissionCurrent
	// AdmissionRevoked: the identity's certificate was refused or removed
	// because its revocation outpoint was spent.
	AdmissionRevoked
	// AdmissionUnchecked: the identity's certificate passed every other check
	// but its revocation check could not be made (strict mode), so it is not
	// admitted now. AdmissionState makes that check again, at most once per
	// UncheckedRetryInterval. An admission a private-home pin holds through
	// such a failed check is unchecked here too.
	AdmissionUnchecked
)

const (
	// UncheckedRetryInterval is the least time between two revocation
	// provider checks of one certificate's revocation outpoint after a check
	// that failed or whose caller gave up, counted from that check,
	// whichever path asks: a fresh presentation (VerifyAny), AdmissionState,
	// Admitted or RestoreAdmission (provider.go). At most one check of an
	// outpoint is in flight at a time; a boot-time RestoreAdmission shares it
	// but is not deferred by an earlier failure (checkAtRestore). Every call
	// in between is answered without a provider call: an unchecked
	// certificate stays refused (fail closed) until a check can be made. An
	// outpoint in the revocation record (revocation.go), whether a check or
	// the spend watcher found it spent, is refused from the record with no
	// provider call at all.
	UncheckedRetryInterval = 30 * time.Second
	// outcomeLifetime is how long a recorded refusal stands before it is
	// derived again: an unchecked certificate is dropped (the identity must
	// present it again), and a revoked one stays revoked while its outpoint
	// is in the revocation record and is dropped once that record was
	// evicted.
	outcomeLifetime = 15 * time.Minute
)

// outcome is the last refusal recorded for one identity. It only chooses
// AdmissionState's refusal code (missing, revoked or unchecked): the
// revocation record (revocation.go), per outpoint, is what keeps a revoked
// outpoint from being admitted. key names the certificate it is about:
// identity, type and outpoint, never a revealed field. expires is when the
// refusal must be derived again, checking whether AdmissionState's check
// of it is in flight.
type outcome struct {
	identity string
	state    AdmissionState
	key      cacheKey
	retry    bool
	expires  time.Time
	checking bool
}

// AdmissionState reports identity's admission as a paid route sees it,
// telling a revoked or an unchecked certificate apart from none. The
// revocation record is consulted before any cached admission: an admission
// of a recorded outpoint never counts, for any identity (admitted). Unlike
// Admitted, a private-home pin does not make an admission current here: one
// whose revocation check could not be made is unchecked. A recorded
// unchecked certificate has its revocation check made again here, at most
// once per UncheckedRetryInterval (check): unspent admits it, spent revokes
// it, and another failure leaves it unchecked. A recorded revocation makes
// no provider check: it stays revoked while its outpoint is recorded.
func (g *Gate) AdmissionState(ctx context.Context, identity string) AdmissionState {
	identity = strings.ToLower(identity)
	if g.admitted(ctx, identity, false) {
		return AdmissionCurrent
	}
	key, state, run := g.claimOutcomeCheck(identity)
	if !run {
		return state
	}
	return g.recheckOutcome(ctx, key, state)
}

// claimOutcomeCheck reads identity's recorded refusal. run is true when the
// caller must make its revocation check now; the record is then marked in
// flight, so concurrent callers answer from it without a second check.
func (g *Gate) claimOutcomeCheck(identity string) (cacheKey, AdmissionState, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	element := g.outcomes[identity]
	if element == nil {
		return cacheKey{}, AdmissionMissing, false
	}
	item := element.Value.(outcome)
	now := g.now()
	expired := !now.Before(item.expires)
	switch {
	case expired && !(item.state == AdmissionRevoked && g.revokedLocked(item.key.outpoint)):
		g.dropOutcomeLocked(identity)
		return cacheKey{}, AdmissionMissing, false
	case expired || item.state != AdmissionUnchecked || !item.retry || item.checking:
		return item.key, item.state, false
	}
	item.checking = true
	element.Value = item
	return item.key, item.state, true
}

// recheckOutcome makes the claimed revocation check for a recorded
// unchecked refusal (prior).
func (g *Gate) recheckOutcome(ctx context.Context, key cacheKey, prior AdmissionState) AdmissionState {
	spent, since, err := g.check(ctx, key.outpoint)
	if err != nil {
		g.noteCheckError(err)
		g.finishOutcomeCheck(key.identity)
		return prior
	}
	if spent {
		g.revokeFound(key.outpoint)
		g.noteOutcome(key.identity, AdmissionRevoked, key, false)
		return AdmissionRevoked
	}
	if err := g.watchOutpoint(key.outpoint); err != nil {
		g.finishOutcomeCheck(key.identity)
		return AdmissionUnchecked
	}
	if err := g.rememberSince(key, key.outpoint, g.now().Add(g.recheck), admit{since: since}); err != nil {
		g.unwatchIfUnused(key.outpoint)
		if errors.Is(err, ErrRevoked) {
			// Recorded revoked while this check was in flight.
			g.noteOutcome(key.identity, AdmissionRevoked, key, false)
			return AdmissionRevoked
		}
		g.finishOutcomeCheck(key.identity)
		return AdmissionUnchecked
	}
	g.clearOutcome(key.identity)
	g.verified.Add(1)
	return AdmissionCurrent
}

func (g *Gate) finishOutcomeCheck(identity string) {
	g.mu.Lock()
	if element := g.outcomes[identity]; element != nil {
		item := element.Value.(outcome)
		item.checking = false
		element.Value = item
	}
	g.mu.Unlock()
}

// noteOutcome records identity's latest refusal in a bounded, oldest-first
// evicted list. Eviction only loses the distinction: an evicted identity is
// still refused, as one with no certificate, and its outpoint's revocation
// record is untouched. A recorded revocation is never replaced by another
// refusal of the same outpoint, so the code stays revoked.
func (g *Gate) noteOutcome(identity string, state AdmissionState, key cacheKey, retry bool) {
	g.mu.Lock()
	g.noteOutcomeLocked(identity, state, key, retry)
	g.mu.Unlock()
}

func (g *Gate) noteOutcomeLocked(identity string, state AdmissionState, key cacheKey, retry bool) {
	item := outcome{identity: identity, state: state, key: key, retry: retry, expires: g.now().Add(outcomeLifetime)}
	if element := g.outcomes[identity]; element != nil {
		if old := element.Value.(outcome); state != AdmissionRevoked && revokes(old, key.outpoint) {
			return
		}
	}
	if element := g.outcomes[identity]; element != nil {
		element.Value = item
		g.outcomeOrder.MoveToBack(element)
		return
	}
	g.outcomes[identity] = g.outcomeOrder.PushBack(item)
	for g.outcomeOrder.Len() > maxAdmissions {
		oldest := g.outcomeOrder.Front()
		g.outcomeOrder.Remove(oldest)
		delete(g.outcomes, oldest.Value.(outcome).identity)
	}
}

// clearOutcome drops identity's recorded refusal when it is admitted again.
// A recorded revocation of an outpoint still in the revocation record
// stays, so the code stays revoked for that certificate.
func (g *Gate) clearOutcome(identity string) {
	g.mu.Lock()
	if element := g.outcomes[identity]; element != nil {
		if item := element.Value.(outcome); item.state == AdmissionRevoked && g.revokedLocked(item.key.outpoint) {
			g.mu.Unlock()
			return
		}
		g.outcomeOrder.Remove(element)
		delete(g.outcomes, identity)
	}
	g.mu.Unlock()
}
