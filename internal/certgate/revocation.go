package certgate

import (
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/spendwatch"
)

// maxRevocations bounds the revocation record: the revocation outpoints the
// gate has learned are spent (BRC-52: a spent revocationOutpoint means the
// certificate is revoked), whoever presented them. A record is final for the
// life of the process: no later answer clears it, neither the provider's nor
// the spend watcher's cached unspent answer, so a revocation a reorg undoes
// takes effect after the next restart. Past the limit the record that was
// refreshed longest ago is evicted, and no check that started before that
// eviction stores an admission (errCheckStale).
const maxRevocations = 10000

// errCheckStale is rememberSince's refusal of a check that started before a
// revocation record was evicted: it may have missed that revocation, so it
// stores nothing. Callers treat it as a check that could not be made.
var errCheckStale = errors.New("certificate revocation check started before the revocation record was trimmed")

// admit is what a revocation check established for an admission
// rememberSince stores.
type admit struct {
	// since is Gate.evictions when the check started (sinceNow: no check,
	// the admission is stored as of now).
	since uint64
	// unchecked: the admission stands only because its revocation check
	// could not be made (strict restore). AdmissionState does not count it.
	unchecked bool
}

// sinceNow is admit.since for an admission backed by no check.
const sinceNow = ^uint64(0)

// canonicalOutpoint is the one form every revocation outpoint takes inside
// the gate, whichever spelling it came in: the spend watcher's own key
// (spendwatch.NormalizeOutpoint), the form its OnSpent callback names. The
// unrevocable "" stays "". ok is false for anything else.
func canonicalOutpoint(outpoint string) (string, bool) {
	if outpoint == "" {
		return "", true
	}
	return spendwatch.NormalizeOutpoint(outpoint)
}

// revokedLocked reports whether outpoint has a recorded revocation.
func (g *Gate) revokedLocked(outpoint string) bool {
	return outpoint != "" && g.recorded[outpoint] != nil
}

// recordRevocationLocked records a spend of outpoint. fresh is new evidence
// of it (a provider check or the spend watcher found it spent): an existing
// record moves last in eviction order. Otherwise an existing record stands
// as it is, and a missing one is recorded.
func (g *Gate) recordRevocationLocked(outpoint string, fresh bool) {
	if outpoint == "" {
		return
	}
	if element := g.recorded[outpoint]; element != nil {
		if fresh {
			g.recordedOrder.MoveToBack(element)
		}
		return
	}
	g.recorded[outpoint] = g.recordedOrder.PushBack(outpoint)
	for g.recordedOrder.Len() > maxRevocations {
		oldest := g.recordedOrder.Front()
		g.recordedOrder.Remove(oldest)
		delete(g.recorded, oldest.Value.(string))
		g.evictions++
	}
}

// admitAllowedLocked applies the revocation record to an admission of
// outpoint backed by a: ErrRevoked while the outpoint is recorded spent,
// whatever a's check found; errCheckStale when a's check started before a
// record was evicted.
func (g *Gate) admitAllowedLocked(outpoint string, a admit) error {
	if outpoint == "" {
		return nil
	}
	if g.revokedLocked(outpoint) {
		return ErrRevoked
	}
	if a.since < g.evictions {
		return errCheckStale
	}
	return nil
}

func (g *Gate) onCandidateSpend(outpoint, spendingTxid string) {
	key, ok := canonicalOutpoint(outpoint)
	if !ok || key == "" {
		return
	}
	g.mu.Lock()
	verify := g.verifySpend
	g.mu.Unlock()
	if verify == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := verify(ctx, key, spendingTxid); err == nil {
			g.revokeOutpoint(key)
		}
	}()
}

// revokeOutpoint records a verified spend of outpoint learned now (the
// spend watcher) and removes every admission and pin on it, for every
// identity.
func (g *Gate) revokeOutpoint(outpoint string) { g.revoke(outpoint, true) }

// revokeFound removes every admission and pin on outpoint after a check
// found it spent. The check recorded the spend already (providerCheck), or
// answered from the record, so an existing record stands as it is.
func (g *Gate) revokeFound(outpoint string) { g.revoke(outpoint, false) }

func (g *Gate) revoke(outpoint string, fresh bool) {
	outpoint, ok := canonicalOutpoint(outpoint)
	if !ok || outpoint == "" {
		return
	}
	g.mu.Lock()
	g.recordRevocationLocked(outpoint, fresh)
	keys := g.byOutpoint[outpoint]
	identities := map[string]cacheKey{}
	for key := range keys {
		identities[key.identity] = key
	}
	for key := range keys {
		g.removeAdmissionLocked(key)
	}
	for identity, key := range identities {
		g.noteOutcomeLocked(identity, AdmissionRevoked, key, false)
	}
	g.revokeUncheckedLocked(outpoint)
	for identity, pinnedOutpoint := range g.pinned {
		if pinnedOutpoint == outpoint {
			delete(g.pinned, identity)
		}
	}
	hooks := g.hooksLocked()
	if len(identities) > 0 {
		_ = g.watch.Watch(outpoint, watchOwner)
	}
	g.mu.Unlock()
	for identity := range identities {
		for _, hook := range hooks {
			hook(identity)
		}
	}
	g.unwatchIfUnused(outpoint)
	for range identities {
		g.revoked.Add(1)
	}
}

// revokeUncheckedLocked turns every identity's recorded unchecked refusal of
// outpoint into a revoked one, so AdmissionState names it revoked. They hold
// no admission: no hook.
func (g *Gate) revokeUncheckedLocked(outpoint string) {
	var unchecked []outcome
	for element := g.outcomeOrder.Front(); element != nil; element = element.Next() {
		if item := element.Value.(outcome); item.state == AdmissionUnchecked && item.key.outpoint == outpoint {
			unchecked = append(unchecked, item)
		}
	}
	for _, item := range unchecked {
		g.noteOutcomeLocked(item.identity, AdmissionRevoked, item.key, false)
	}
}
