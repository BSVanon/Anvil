package gateway

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/errclass"
)

// pollJob is one origin due for a latest-version read, with what the index
// last read for it.
type pollJob struct {
	origin, latest string
	rooted         bool
}

// round is one pass of the builder: follow SetOrigins' list, read the
// latest versions that are due, queue the scans that are due and, when
// anything changed, publish a new view.
func (x *ScopeIndex) round(ctx context.Context) {
	now := x.now()
	for _, p := range x.sync(now) {
		if ctx.Err() != nil {
			return
		}
		x.poll(p, now)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.dispatch(now)
	if x.dirty {
		x.publish()
	}
}

// sync drops the entries of origins no longer listed, adds entries for new
// ones, and returns the entries due for a latest-version read. Dropping an
// origin frees room under the outpoint cap, so it also lets every origin
// refused at the cap try again.
func (x *ScopeIndex) sync(now time.Time) []pollJob {
	x.mu.Lock()
	defer x.mu.Unlock()
	listed := make(map[string]bool, len(x.want))
	for _, o := range x.want {
		listed[o] = true
	}
	freed := false
	for o, e := range x.entries {
		if !listed[o] {
			x.stored -= e.held
			delete(x.entries, o)
			x.scope.forget(o)
			x.dirty, freed = true, true
		}
	}
	var due []pollJob
	for _, o := range x.want {
		e := x.entries[o]
		if e == nil {
			e = &indexEntry{}
			x.entries[o] = e
			x.dirty = true
		}
		if freed && e.capped {
			e.capped, e.latest, e.nextPoll = false, "", time.Time{}
		}
		if !now.Before(e.nextPoll) {
			due = append(due, pollJob{origin: o, latest: e.latest, rooted: e.rooted})
		}
	}
	if freed {
		// Do not let a later origin's version read hold removed entries in
		// the request view for the rest of this round.
		x.publish()
	}
	return due
}

// poll reads p's latest version and, only when it changed (or the history
// did not reach it last time), the versions before it. It never scans.
func (x *ScopeIndex) poll(p pollJob, now time.Time) {
	pin := x.pinFor(p.origin)
	got, err := NewPinnedVersions(x.versions, p.origin, pin).Latest(p.origin)
	latest, ok := parseOutpoint(got)
	if err != nil || !ok {
		x.mu.Lock()
		defer x.mu.Unlock()
		if e := x.entries[p.origin]; e != nil {
			e.nextPoll = now.Add(x.cfg.tick)
			if pin.Kind != "" {
				// A reorged-away or otherwise unprovable pin is a fail-closed
				// condition. Do not leave a formerly valid pinned scope public.
				x.stored -= e.held
				e.held, e.latest, e.roots, e.result = 0, "", nil, nil
				e.scannedFor, e.resultRoots = "", nil
				x.scope.forget(p.origin)
				x.dirty = true
				x.publish()
			}
		}
		if now.Sub(x.warned) >= time.Minute {
			x.warned = now
			reason := errclass.Reason(err)
			if pin.Kind != "" && errors.Is(err, ErrPinnedUnavailable) {
				reason = "pinned version unavailable"
			}
			x.logger.Warn("content index: an origin's latest version is unavailable; trying again", "error_class", errclass.ErrorClass(err), "reason", reason)
		}
		return
	}
	var roots []string
	rooted := p.rooted
	if latest != p.latest || !p.rooted {
		var versions []string
		versions, rooted = x.scope.versionRoots(p.origin, latest)
		roots = rootsOf(p.origin, latest, versions, x.limitsFor(p.origin).MaxOutpoints)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.applyPoll(p.origin, latest, roots, rooted, now)
}

// applyPoll records a read latest version. roots is nil when nothing but
// the time of the read changed.
func (x *ScopeIndex) applyPoll(origin, latest string, roots []string, rooted bool, now time.Time) {
	e := x.entries[origin]
	if e == nil {
		return
	}
	e.nextPoll = now.Add(x.cfg.versionPoll)
	if roots == nil || (e.capped && latest == e.latest) {
		return
	}
	e.capped = false
	drop := e.result != nil && !e.keepsResult(latest, roots)
	rootsNarrowed := omitsAny(roots, e.roots)
	held := len(roots)
	if e.result != nil && !drop { // the last scope stays until the new version's scan lands
		held += len(e.result.set)
	}
	if !x.fit(e, held) {
		x.refuse(e, origin, latest)
		return
	}
	if drop {
		// The held scope reaches a version that is not a root any more.
		// Drop it and its scope-cache entry at once, publishing only the
		// new roots, so the index fails closed on every outpoint that scan
		// reached until the new scan lands — rather than keep serving
		// content only a version outside the new roots reached.
		if slices.Contains(roots, e.scannedFor) {
			x.logger.Warn("content index: origin's last scan is not rooted within its current version roots; dropping it until rescanned")
		} else {
			x.logger.Warn("content index: origin's latest version rolled back; dropping its stale scope until rescanned")
		}
		e.result, e.scannedFor, e.resultRoots = nil, "", nil
		x.scope.forget(origin)
	}
	e.latest, e.roots, e.rooted = latest, roots, rooted
	x.dirty = true
	if drop {
		// A later poll must not extend the lifetime of the held scan that was
		// just dropped. Publish the replacement roots while x.mu is held.
		x.publish()
	} else if rootsNarrowed {
		// A rollback can remove an old root even when no scan has landed yet.
		x.publish()
	}
}

func omitsAny(current, previous []string) bool {
	for _, outpoint := range previous {
		if !slices.Contains(current, outpoint) {
			return true
		}
	}
	return false
}

// keepsResult is whether e's held scan may stay published beside roots,
// latest's, until latest's own scan lands: when it was scanned for latest
// itself, or when every root it was scanned with is still among roots. A
// rollback fails that (the version it was scanned for is gone from the
// history: see rollbackLocked, internal/ordtrack/chain.go, which deletes
// the rolled-back links outright), and so does the version window moving
// on past an origin's first scopeMaxVersionRoots versions (its oldest roots
// are no longer roots), and so does a scan whose roots are not known.
func (e *indexEntry) keepsResult(latest string, roots []string) bool {
	if latest == e.scannedFor {
		return true
	}
	if e.resultRoots == nil {
		return false
	}
	now := make(map[string]struct{}, len(roots))
	for _, r := range roots {
		now[r] = struct{}{}
	}
	for _, r := range e.resultRoots {
		if _, ok := now[r]; !ok {
			return false
		}
	}
	return true
}

// rootsOf is what an origin admits before any scan: itself, its latest
// version and the versions before it (versionRoots), normalized.
func rootsOf(origin, latest string, versions []string, maxOutpoints int) []string {
	roots := []string{origin}
	if latest != origin {
		roots = append(roots, latest)
	}
	for _, v := range versions {
		if len(roots) >= maxOutpoints {
			break
		}
		if n, ok := parseOutpoint(v); ok && n != origin && n != latest {
			roots = append(roots, n)
		}
	}
	return roots
}

// dispatch queues, in SetOrigins' order, a scan for every entry whose
// scope is not indexed for its latest version, and for every incomplete
// scan whose retry time has come. Each entry has at most one scan queued.
func (x *ScopeIndex) dispatch(now time.Time) {
	for _, o := range x.want {
		e := x.entries[o]
		if e == nil || e.queued != "" || e.capped || e.latest == "" {
			continue
		}
		if e.result != nil && e.scannedFor == e.latest &&
			(e.result.expires.IsZero() || now.Before(e.retryAt)) && !x.scope.followRefreshDue(e.result, now) {
			continue
		}
		limits := x.limitsForLocked(o)
		select {
		case x.jobs <- indexJob{origin: o, latest: e.latest, limits: limits}:
			e.queued, e.queuedLimits = e.latest, limits
		default:
			return
		}
	}
}

// finish records a worker's scan. A scan for a version that is no longer
// the latest is dropped; one that does not fit under the outpoint cap
// refuses its origin.
func (x *ScopeIndex) finish(job indexJob, result *scopeResult) {
	defer x.wake()
	job.limits = normalizeScopeLimits(job.limits)
	x.mu.Lock()
	defer x.mu.Unlock()
	e := x.entries[job.origin]
	if e == nil {
		x.scope.forgetKey(job.origin, job.latest, job.limits)
		return
	}
	if e.queued == job.latest && e.queuedLimits == job.limits {
		e.queued, e.queuedLimits = "", ScopeLimits{}
	}
	if e.capped || e.latest != job.latest || x.limitsForLocked(job.origin) != job.limits || result == nil {
		// Not taken: the scope cache keeps no result the cap does not count.
		// Each entry has one scan at a time, so this is the result just made.
		x.scope.forgetKey(job.origin, job.latest, job.limits)
		return
	}
	admittedRoots := slices.DeleteFunc(append([]string(nil), e.roots...), func(root string) bool { return !result.has(root) })
	if !x.fit(e, len(admittedRoots)+len(result.set)) {
		x.refuse(e, job.origin, job.latest)
		return
	}
	e.roots = admittedRoots
	e.result, e.scannedFor = result, job.latest
	// e.roots are latest's roots, which versionRoots reads from the same
	// immutable history up to latest as the scan did; while the history
	// did not reach latest they are only a part, so the scan's own are
	// not known.
	e.resultRoots = nil
	if e.rooted {
		e.resultRoots = e.roots
	}
	if result.expires.IsZero() {
		e.retry = 0
	} else {
		e.retry = min(max(2*e.retry, indexRetryMin), indexRetryMax)
		e.retryAt = x.now().Add(e.retry)
	}
	x.dirty = true
}

// fit makes held e's count of outpoints if the index stays under its cap.
// Every outpoint an entry holds counts, its roots and its scan's set alike,
// so one two origins share counts twice: the cap bounds memory, not just
// the view.
func (x *ScopeIndex) fit(e *indexEntry, held int) bool {
	if x.stored-e.held+held > x.cfg.maxOutpoints {
		return false
	}
	x.stored += held - e.held
	e.held = held
	return true
}

// refuse drops all an entry holds and keeps its outpoints out of the view
// until a listed origin is dropped or it gets a new latest version.
func (x *ScopeIndex) refuse(e *indexEntry, origin, latest string) {
	x.stored -= e.held
	*e = indexEntry{latest: latest, rooted: e.rooted, capped: true, queued: e.queued, queuedLimits: e.queuedLimits, nextPoll: e.nextPoll}
	x.scope.forget(origin)
	x.dirty = true
	// Both poll-time and finished-scan cap refusals withdraw everything the
	// entry held, so publish before either caller releases x.mu.
	x.publish()
	x.logger.Warn("content index: origin refused, its scope does not fit under the index cap", "outpoints_cap", x.cfg.maxOutpoints)
}

// forget drops origin's cached scan from the index's scope cache, so a
// result the index does not hold keeps no memory there, and forgets the
// same outpoints from the negative-fetch cache, so a removed or
// rolled-back origin's failed fetches do not outlive it either. An
// outpoint another origin's scope also references is forgotten too —
// the negative-fetch cache has no per-origin attribution to check
// against — costing at most one premature retry for that other origin.
func (c *scopeCache) forget(origin string) {
	c.mu.Lock()
	var outpoints []string
	for key := range c.keyOf[origin] {
		if result := c.byKey[key]; result != nil {
			for op := range result.set {
				outpoints = append(outpoints, op)
			}
		}
		delete(c.byKey, key)
		delete(c.warned, key)
		delete(c.counted, key)
	}
	delete(c.keyOf, origin)
	c.mu.Unlock()
	if neg, ok := c.content.(*negativeCachingFetcher); ok {
		neg.forgetOutpoints(outpoints)
	}
}

// rebuild publishes a new view: the union of every admitted entry's
// roots and scope, every listed origin, and the progress. An origin refused
// at the outpoint cap stays listed: its sequence forms hold no outpoints,
// so the cap, which bounds memory, has no reason to refuse them.
func (x *ScopeIndex) rebuild() {
	v := &indexView{
		outpoints: make(map[string]struct{}, x.stored),
		origins:   make(map[string]struct{}, len(x.want)),
	}
	st := content.IndexStatus{Origins: len(x.want) + x.cut, OriginsRefused: x.cut, OutpointsCap: x.cfg.maxOutpoints}
	for _, o := range x.want {
		v.origins[o] = struct{}{}
		e := x.entries[o]
		if e != nil && e.capped {
			st.OriginsRefused++
			continue
		}
		if e == nil {
			continue
		}
		for _, op := range e.roots {
			v.outpoints[op] = struct{}{}
		}
		if e.result == nil {
			continue
		}
		for op := range e.result.set {
			v.outpoints[op] = struct{}{}
		}
		if e.scannedFor == e.latest {
			st.OriginsScanned++
			if !e.result.expires.IsZero() {
				st.OriginsIncomplete++
			}
		}
	}
	st.Outpoints = len(v.outpoints)
	st.Warm = st.OriginsScanned+st.OriginsRefused == st.Origins
	v.status = st
	x.view.Store(v)
}

// publish rebuilds the immutable request view and records that it includes
// every index-state change made so far. The caller holds x.mu.
func (x *ScopeIndex) publish() {
	x.rebuild()
	x.dirty = false
}
