package gateway

import (
	"strings"
	"testing"
	"time"
)

// windowIndex is an index driven by hand, without Run, over one origin whose
// version history the test sets: poll feeds it a latest version the way
// ScopeIndex.poll does, and land accepts a finished scan for one through
// finish, as a worker would.
type windowIndex struct {
	t       *testing.T
	x       *ScopeIndex
	logs    *logBuffer
	origin  string
	history []string
}

func newWindowIndex(t *testing.T, origin string) *windowIndex {
	w := &windowIndex{t: t, origin: origin}
	w.x, w.logs = newTestIndex(t, newIndexContent(), nil, func(cfg *ScopeIndexConfig) { cfg.maxOutpoints = 10_000 })
	w.x.scope.history = func(string) []string { return append([]string(nil), w.history...) }
	w.x.want = []string{origin}
	w.x.entries[origin] = &indexEntry{}
	return w
}

// poll reads latest as the origin's latest version, with the roots the
// current history gives it, rooted or not as the history says.
func (w *windowIndex) poll(latest string) {
	versions, rooted := w.x.scope.versionRoots(w.origin, latest)
	w.pollRoots(latest, rootsOf(w.origin, latest, versions, w.x.scope.limits.MaxOutpoints), rooted)
}

func (w *windowIndex) pollRoots(latest string, roots []string, rooted bool) {
	w.x.mu.Lock()
	defer w.x.mu.Unlock()
	w.x.applyPoll(w.origin, latest, roots, rooted, time.Now())
	w.x.rebuild()
}

// land accepts a complete scan for latest that reached its roots and refs.
func (w *windowIndex) land(latest string, roots []string, refs ...string) {
	set := make(map[string]struct{}, len(roots)+len(refs))
	for _, op := range append(append([]string(nil), roots...), refs...) {
		set[op] = struct{}{}
	}
	w.x.finish(indexJob{origin: w.origin, latest: latest}, &scopeResult{set: set, complete: true})
	w.x.mu.Lock()
	defer w.x.mu.Unlock()
	w.x.rebuild()
}

func (w *windowIndex) roots() []string {
	w.x.mu.Lock()
	defer w.x.mu.Unlock()
	return w.x.entries[w.origin].roots
}

// Past an origin's first scopeMaxVersionRoots versions, a held scan stops
// being published the moment the version window moves past one of the
// roots it was scanned with, even while the new latest still descends from
// the latest that scan was for: its oldest version and what only that
// version referenced are refused until the new scan lands, not served from
// outside the current window for as long as rescans keep being overtaken.
func TestScopeIndexDropsHeldScanOnceTheWindowLeavesItsRoots(t *testing.T) {
	origin := testOutpoint(1, 0)
	w := newWindowIndex(t, origin)
	w.history = []string{origin}
	for i := 1; i <= scopeMaxVersionRoots+2; i++ {
		w.history = append(w.history, testOutpoint(100+i, 0))
	}
	full := w.history
	v1, v500, v501, v502 := full[1], full[scopeMaxVersionRoots], full[scopeMaxVersionRoots+1], full[scopeMaxVersionRoots+2]
	onlyV1 := testOutpoint(20_000, 0) // a file only v1 references

	w.history = full[:scopeMaxVersionRoots+1] // origin, v1..v500
	w.poll(v500)
	w.land(v500, w.roots(), onlyV1)
	if !w.x.Has(v1) || !w.x.Has(onlyV1) {
		t.Fatal("the scan for v500 is not published")
	}

	// v501: the window (origin, v501 and the 500 versions before it) still
	// holds every root of the v500 scan, so that scan stays published while
	// v501's own is pending.
	w.history = full[:scopeMaxVersionRoots+2]
	w.poll(v501)
	if !w.x.Has(v1) || !w.x.Has(onlyV1) {
		t.Fatal("the v500 scan was dropped though every root it was scanned with is still a root")
	}

	// v502, before v501's scan lands: v1 has left the window, so the v500
	// scan can no longer be published, even though v502 descends from v501.
	w.history = full
	w.poll(v502)
	if w.x.Has(v1) || w.x.Has(onlyV1) {
		t.Fatal("the held scan is still published with a root outside the current window")
	}
	for _, op := range []string{origin, full[2], v500, v501, v502} {
		if !w.x.Has(op) {
			t.Fatalf("current root %s is not admitted at once", op)
		}
	}
	if !strings.Contains(w.logs.String(), "not rooted within its current version roots") {
		t.Fatalf("the dropped scan is not logged: %s", w.logs.String())
	}

	// v502's own scan lands without v1's file: it stays refused.
	w.land(v502, w.roots())
	if w.x.Has(v1) || w.x.Has(onlyV1) || !w.x.Has(full[2]) {
		t.Fatal("wrong scope after the scan for v502")
	}
}

// A scan accepted while its version's history was not yet read whole has
// roots that are not known, so it is dropped at the next version change
// instead of being trusted to fit the new roots; a re-read at the same
// latest keeps it.
func TestScopeIndexDropsAScanWithUnknownRootsOnTheNextVersion(t *testing.T) {
	origin, v1, v2, ref := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0), testOutpoint(30, 0)
	w := newWindowIndex(t, origin)
	w.history = []string{origin} // does not reach v1 yet
	w.poll(v1)
	w.land(v1, []string{origin, v1}, ref)
	if !w.x.Has(ref) {
		t.Fatal("the scan for v1 is not published")
	}
	w.history = []string{origin, v1}
	w.poll(v1) // the same latest, now rooted: still that scan's own version
	if !w.x.Has(ref) {
		t.Fatal("a re-read of the same latest dropped its scan")
	}
	w.history = []string{origin, v1, v2}
	w.poll(v2)
	if w.x.Has(ref) {
		t.Fatal("a scan with unknown roots stayed published past a version change")
	}
	if !w.x.Has(origin) || !w.x.Has(v1) || !w.x.Has(v2) {
		t.Fatal("the new roots are not admitted at once")
	}
}
