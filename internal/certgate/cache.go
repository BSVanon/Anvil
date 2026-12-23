package certgate

import (
	"container/list"
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const restoredAdmissionType = "private-home-restored"

func (g *Gate) freshAdmission(key cacheKey, outpoint string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	adm, ok := g.cache[key]
	return ok && adm.outpoint == outpoint && now.Before(adm.expires) && !g.revokedLocked(outpoint)
}

// AdmissionOutpoint returns one current admission's revocation outpoint. An
// empty outpoint with ok=true represents an explicitly allowed unrevocable
// certificate.
func (g *Gate) AdmissionOutpoint(ctx context.Context, identity string) (string, bool) {
	identity = strings.ToLower(identity)
	if !g.Admitted(ctx, identity) {
		return "", false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for element := g.order.Back(); element != nil; element = element.Prev() {
		key := element.Value.(cacheKey)
		admission := g.cache[key]
		if key.identity == identity && !g.revokedLocked(admission.outpoint) &&
			(admission.outpoint == "" || g.now().Before(admission.expires)) {
			return admission.outpoint, true
		}
	}
	return "", false
}

// AdmissionMatches closes the write-time race between fetching an admission
// outpoint and persisting a gated object. If revocation removed the cache entry
// in between, the caller must undo the write.
func (g *Gate) AdmissionMatches(identity, outpoint string) bool {
	identity = strings.ToLower(identity)
	outpoint, ok := canonicalOutpoint(outpoint)
	if !ok {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	pinnedOutpoint, pinned := g.pinned[identity]
	if !pinned || pinnedOutpoint != outpoint || g.revokedLocked(outpoint) {
		return false
	}
	for key, admission := range g.cache {
		if key.identity == identity && admission.outpoint == outpoint {
			return true
		}
	}
	return false
}

// RestoreAdmission rebuilds the revocation check/watch for a persisted claim.
// It does not trust the stored binding as proof: a revocable outpoint is
// checked, and a verified spend of it gives ErrRevoked, the one result that
// means the claim must be revoked: that spend is recorded, and every
// admission and pin on the outpoint, for every identity, is removed. A
// recorded revocation refuses the restore the same way, from the record,
// with no provider call. When the check itself cannot be made
// (every provider failing, or ctx ending), the admission is restored all
// the same, in either revocation mode, watched, pinned and due for another
// check within lazyRetry, and the result wraps ErrRestoredUnchecked: an
// outage at restore time must never revoke a valid member. In strict mode
// it is stored unchecked in the same step, so AdmissionState never counts
// it. Any other error means the admission could not be rebuilt at all. The
// outpoint may be spelt "txid.vout" or "txid_vout".
func (g *Gate) RestoreAdmission(ctx context.Context, identity, outpoint string) error {
	identity = strings.ToLower(identity)
	raw, err := hex.DecodeString(identity)
	if err != nil {
		return ErrRefused
	}
	if _, err := ec.ParsePubKey(raw); err != nil {
		return ErrRefused
	}
	outpoint, ok := canonicalOutpoint(outpoint)
	if !ok {
		return ErrRefused
	}
	key := cacheKey{identity: identity, typ: restoredAdmissionType, outpoint: outpoint}
	if outpoint == "" {
		if err := g.remember(key, "", g.now().Add(g.recheck)); err != nil {
			return err
		}
		_, err := g.PinAdmission(identity, "")
		return err
	}
	spent, since, checkErr := g.checkAtRestore(ctx, outpoint)
	expires, found := g.now().Add(g.recheck), admit{since: since}
	if checkErr != nil {
		g.noteCheckError(checkErr)
		expires, found.unchecked = g.now().Add(min(g.recheck, lazyRetry)), g.strict
	} else if spent {
		g.revokeFound(outpoint)
		return ErrRevoked
	}
	if err := g.watchOutpoint(outpoint); err != nil {
		return err
	}
	if err := g.rememberSince(key, outpoint, expires, found); err != nil {
		g.unwatchIfUnused(outpoint)
		return err
	}
	if g.testRestoreStored != nil {
		g.testRestoreStored()
	}
	if _, err := g.PinAdmission(identity, outpoint); err != nil {
		g.forget(key)
		return err
	}
	if checkErr != nil {
		return fmt.Errorf("%w: %w", ErrRestoredUnchecked, checkErr)
	}
	return nil
}

// remember caches key's admission until expires, backed by no check: never
// over a recorded revocation of outpoint.
func (g *Gate) remember(key cacheKey, outpoint string, expires time.Time) error {
	return g.rememberSince(key, outpoint, expires, admit{since: sinceNow})
}

// rememberSince caches key's admission until expires, as found establishes,
// in one step under the lock. The revocation record is consulted first
// (admitAllowedLocked): a recorded revocation of outpoint refuses
// (ErrRevoked), whatever found's check answered, and a check that started
// before a record was evicted stores nothing (errCheckStale).
func (g *Gate) rememberSince(key cacheKey, outpoint string, expires time.Time, found admit) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.admitAllowedLocked(outpoint, found); err != nil {
		return err
	}
	if old, ok := g.cache[key]; ok {
		if old.outpoint != outpoint {
			g.removeOutpointKey(old.outpoint, key)
		}
	} else {
		for len(g.cache) >= maxAdmissions {
			var victim *list.Element
			for element := g.order.Front(); element != nil; element = element.Next() {
				oldKey := element.Value.(cacheKey)
				old := g.cache[oldKey]
				pinnedOutpoint, pinned := g.pinned[oldKey.identity]
				if !pinned || pinnedOutpoint != old.outpoint {
					victim = element
					break
				}
			}
			if victim == nil {
				return ErrAdmissionFull
			}
			g.removeAdmissionLocked(victim.Value.(cacheKey))
		}
		element := g.order.PushBack(key)
		g.orderByKey[key] = element
		if g.byIdentity[key.identity] == nil {
			g.byIdentity[key.identity] = map[cacheKey]struct{}{}
		}
		g.byIdentity[key.identity][key] = struct{}{}
	}
	g.cache[key] = admission{outpoint: outpoint, expires: expires, unchecked: found.unchecked}
	if outpoint != "" {
		if g.byOutpoint[outpoint] == nil {
			g.byOutpoint[outpoint] = map[cacheKey]struct{}{}
		}
		g.byOutpoint[outpoint][key] = struct{}{}
	}
	return nil
}

func (g *Gate) forget(key cacheKey) {
	g.mu.Lock()
	defer g.mu.Unlock()
	adm, ok := g.cache[key]
	if !ok {
		return
	}
	pinnedOutpoint, hasPin := g.pinned[key.identity]
	if hasPin && pinnedOutpoint == adm.outpoint {
		return
	}
	g.removeAdmissionLocked(key)
}

// reschedulePinned holds a pinned admission through a revocation check that
// could not be made: unchecked, due again at expires. It reports whether the
// pin still holds it, read under the lock, so callers that shared one
// failed check agree. Only the caller whose snapshot is still current moves
// its expiry; a later write (another caller's reschedule or a check that
// succeeded) stands.
func (g *Gate) reschedulePinned(key cacheKey, expected admission, expires time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	adm, ok := g.cache[key]
	if !ok || adm.outpoint != expected.outpoint || g.revokedLocked(adm.outpoint) {
		return false
	}
	pinnedOutpoint, pinned := g.pinned[key.identity]
	if !pinned || pinnedOutpoint != adm.outpoint {
		return false
	}
	if adm == expected {
		adm.expires, adm.unchecked = expires, true
		g.cache[key] = adm
	}
	return true
}

func (g *Gate) removeAdmissionLocked(key cacheKey) {
	adm, ok := g.cache[key]
	if !ok {
		return
	}
	delete(g.cache, key)
	if keys := g.byIdentity[key.identity]; keys != nil {
		if delete(keys, key); len(keys) == 0 {
			delete(g.byIdentity, key.identity)
		}
	}
	if element := g.orderByKey[key]; element != nil {
		g.order.Remove(element)
		delete(g.orderByKey, key)
	}
	g.removeOutpointKey(adm.outpoint, key)
}

func (g *Gate) removeOutpointKey(outpoint string, key cacheKey) {
	keys := g.byOutpoint[outpoint]
	delete(keys, key)
	if outpoint != "" && len(keys) == 0 {
		delete(g.byOutpoint, outpoint)
		g.watch.Unwatch(outpoint, watchOwner)
	}
}

// PinAdmission keeps the admission and its watch until the private-home claim
// that uses it is removed. The returned value is the previous pinned outpoint.
func (g *Gate) PinAdmission(identity, outpoint string) (string, error) {
	identity = strings.ToLower(identity)
	outpoint, ok := canonicalOutpoint(outpoint)
	g.mu.Lock()
	defer g.mu.Unlock()
	found := false
	for key, admission := range g.cache {
		if ok && key.identity == identity && admission.outpoint == outpoint && !g.revokedLocked(outpoint) {
			found = true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("%w: admission is no longer current", ErrWatchUnavailable)
	}
	if outpoint != "" {
		if err := g.watchOutpoint(outpoint); err != nil {
			return "", fmt.Errorf("%w: %v", ErrWatchUnavailable, err)
		}
	}
	previous, existed := g.pinned[identity]
	if !existed && len(g.pinned) >= maxAdmissions {
		return "", ErrAdmissionFull
	}
	g.pinned[identity] = outpoint
	return previous, nil
}

// UnpinAdmission releases a private-home claim's cache protection.
func (g *Gate) UnpinAdmission(identity string) {
	g.mu.Lock()
	delete(g.pinned, strings.ToLower(identity))
	g.mu.Unlock()
}

func (g *Gate) unwatchIfUnused(outpoint string) {
	if outpoint == "" {
		return
	}
	g.mu.Lock()
	if len(g.byOutpoint[outpoint]) == 0 {
		g.watch.Unwatch(outpoint, watchOwner)
	}
	g.mu.Unlock()
}

// OnRevoke installs one hook for a use. Replacing a hook is intentional.
func (g *Gate) OnRevoke(use string, hook func(identity string)) {
	g.mu.Lock()
	if hook == nil {
		delete(g.hooks, use)
	} else {
		g.hooks[use] = hook
	}
	g.mu.Unlock()
}

// SetSpendVerifier supplies the candidate-spend verifier used by the watcher.
func (g *Gate) SetSpendVerifier(fn func(context.Context, string, string) (int, error)) {
	g.mu.Lock()
	g.verifySpend = fn
	g.mu.Unlock()
}

func (g *Gate) hooksLocked() []func(string) {
	hooks := make([]func(string), 0, len(g.hooks))
	for _, hook := range g.hooks {
		hooks = append(hooks, hook)
	}
	return hooks
}

// Stats returns the stable counters exposed by /stats.
func (g *Gate) Stats() map[string]int64 {
	return map[string]int64{
		"certgate_verified":     g.verified.Load(),
		"certgate_refused":      g.refused.Load(),
		"certgate_revoked":      g.revoked.Load(),
		"certgate_check_errors": g.checkError.Load(),
	}
}
