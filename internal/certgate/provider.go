package certgate

import (
	"context"
	"errors"
	"time"
)

// errCheckDeferred is check's answer when it made no provider call: the
// outpoint's last check failed, or its caller gave up, less than
// UncheckedRetryInterval ago, another caller's check failed or was given up
// while this one waited for it, or this caller gave up waiting. Callers
// treat it as a failed check (strict mode refuses) but count no check error.
var errCheckDeferred = errors.New("certificate revocation check deferred")

// providerCheck is one revocation outpoint's provider check: the one in
// flight, or the last one, kept while its failure stands. since is
// Gate.evictions when it started (rememberSince).
type providerCheck struct {
	done     chan struct{} // closed when the check ends
	inFlight bool
	at       time.Time // when the check was made
	since    uint64
	spent    bool
	failed   bool // the provider failed, or the caller gave up first
}

// check is the revocation provider check of outpoint, for every caller that
// asks the provider about a certificate: VerifyAny/Verify, AdmissionState
// and Admitted (RestoreAdmission uses checkAtRestore). An outpoint in the
// revocation record (revocation.go) is answered spent from it, with no
// provider call: a recorded revocation is final. At most one check of an
// outpoint is in flight: a caller that asks meanwhile waits for it and
// shares its answer. A failed check, and one whose caller gave up before the
// provider answered, stands for UncheckedRetryInterval from when it was
// made, answered with errCheckDeferred, so during an outage one certificate
// costs the provider at most one check per interval whichever path asks. A
// spent answer is recorded in the revocation record in the same step. No
// other answer is kept: the admission cache holds those. since is
// Gate.evictions when the provider call started (when it made none, when it
// was asked); an unspent answer admits only through rememberSince. The
// check records whether the provider answered, for Readiness; a caller that
// gave up teaches nothing about the provider.
func (g *Gate) check(ctx context.Context, outpoint string) (spent bool, since uint64, err error) {
	return g.providerCheck(ctx, outpoint, true)
}

// checkAtRestore is check for RestoreAdmission, the once-per-boot rebuild of
// a persisted private-home claim: it shares a check in flight, but a recent
// failure does not defer it (a recorded revocation still answers from the
// record). A restore never refuses on a failed check (it keeps the claim
// unchecked), and the verification it can make may have changed since that
// failure (startup wiring), so a genuine spend revokes at once. Its own
// failure still defers every other caller.
func (g *Gate) checkAtRestore(ctx context.Context, outpoint string) (bool, uint64, error) {
	return g.providerCheck(ctx, outpoint, false)
}

func (g *Gate) providerCheck(ctx context.Context, outpoint string, interval bool) (spent bool, since uint64, err error) {
	g.mu.Lock()
	now, asked := g.now(), g.evictions
	slot := g.checks[outpoint]
	switch {
	case g.revokedLocked(outpoint):
		g.mu.Unlock()
		return true, asked, nil // refused from the revocation record
	case slot != nil && slot.inFlight:
		g.mu.Unlock()
		return g.waitProviderCheck(ctx, slot)
	case interval && slot != nil && now.Sub(slot.at) < UncheckedRetryInterval:
		g.mu.Unlock()
		return false, asked, errCheckDeferred
	}
	if slot == nil && !g.roomForProviderCheckLocked(now) {
		g.mu.Unlock()
		return false, asked, errCheckDeferred
	}
	slot = &providerCheck{done: make(chan struct{}), inFlight: true, at: now, since: g.evictions}
	g.checks[outpoint] = slot
	g.mu.Unlock()

	spent, _, err = g.watch.Check(ctx, outpoint)
	if gaveUp := err != nil && ctx.Err() != nil; !gaveUp {
		g.checkFailed.Store(err != nil)
	}
	g.mu.Lock()
	slot.inFlight, slot.spent, slot.failed = false, spent, err != nil
	if err == nil {
		delete(g.checks, outpoint)
	}
	if err == nil && spent {
		g.recordRevocationLocked(outpoint, true)
	}
	close(slot.done)
	g.mu.Unlock()
	return spent, slot.since, err
}

// waitProviderCheck shares the answer of the check in flight. A failure, or
// a check whose caller gave up, is errCheckDeferred here: it was counted
// once, by the caller that made it, and stands for its interval.
func (g *Gate) waitProviderCheck(ctx context.Context, slot *providerCheck) (bool, uint64, error) {
	select {
	case <-slot.done:
	case <-ctx.Done():
		return false, slot.since, errCheckDeferred
	}
	if slot.failed {
		return false, slot.since, errCheckDeferred
	}
	return slot.spent, slot.since, nil
}

// roomForProviderCheckLocked bounds the kept checks: past maxAdmissions it
// drops every one whose interval has passed, and with still no room the
// caller makes no check (fail closed). Certificates come only from the
// configured certifiers, so the bound is reached only by real members.
func (g *Gate) roomForProviderCheckLocked(now time.Time) bool {
	if len(g.checks) < maxAdmissions {
		return true
	}
	for outpoint, slot := range g.checks {
		if !slot.inFlight && now.Sub(slot.at) >= UncheckedRetryInterval {
			delete(g.checks, outpoint)
		}
	}
	return len(g.checks) < maxAdmissions
}

// noteCheckError counts a failed provider check; a deferred one made none.
func (g *Gate) noteCheckError(err error) {
	if !errors.Is(err, errCheckDeferred) {
		g.checkError.Add(1)
	}
}
