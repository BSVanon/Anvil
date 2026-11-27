package gateway

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// Until an origin's scope is scanned the index admits the origin itself and
// nothing it references; once warm it admits every file the origin's page
// references, and an outpoint nothing references never.
func TestScopeIndexWarmsFailClosedThenAdmitsTheAppsFiles(t *testing.T) {
	c := newIndexContent()
	origin, stray := testOutpoint(1, 0), testOutpoint(99, 0)
	files := make([]string, 6)
	for i := range files {
		files[i] = testOutpoint(10+i, 0)
	}
	app(c, origin, files...)
	c.set(stray, "stray")
	hold := make(chan struct{})
	c.hold = hold

	x, _ := newTestIndex(t, c, nil, nil)
	if st := x.Status(); st.Warm || x.Has(origin) || x.HasOrigin(origin) {
		t.Fatalf("before Run: %+v", st)
	}
	runTestIndex(t, x, []string{origin})
	waitIndex(t, "the origin to be admitted before its scan", func() bool { return x.Has(origin) })
	if st := x.Status(); st.Warm || st.Origins != 1 || st.OriginsScanned != 0 || st.Outpoints != 1 || !x.HasOrigin(origin) {
		t.Fatalf("warming: %+v", st)
	}
	for _, f := range append(files, stray) {
		if x.Has(f) {
			t.Fatalf("%s admitted before the scan", f)
		}
	}

	close(hold)
	waitIndex(t, "the index to warm", func() bool { return x.Status().Warm })
	for _, f := range files {
		if !x.Has(f) {
			t.Fatalf("referenced file %s not admitted", f)
		}
	}
	if x.Has(stray) || x.HasOrigin(stray) || x.HasOrigin(files[0]) {
		t.Fatal("an outpoint nothing references was admitted")
	}
	if st := x.Status(); st.OriginsScanned != 1 || st.OriginsIncomplete != 0 || st.Outpoints != 7 || st.OutpointsCap != indexMaxOutpoints {
		t.Fatalf("warm: %+v", st)
	}
}

// Lookups only read the built view: a burst for outpoints nothing
// references starts no scan and fetches nothing.
func TestScopeIndexLookupsNeverScan(t *testing.T) {
	c := newIndexContent()
	origin := testOutpoint(1, 0)
	app(c, origin, testOutpoint(2, 0))
	x, _ := startIndex(t, c, nil, []string{origin}, nil)
	waitIndex(t, "the index to warm", func() bool { return x.Status().Warm })
	fetches, scans := c.calls.Load(), x.Scans()
	if scans != 1 || fetches != 2 {
		t.Fatalf("building: %d scans, %d fetches", scans, fetches)
	}
	for i := 0; i < 20000; i++ {
		op := testOutpoint(1000+i, i%3)
		if x.Has(op) || x.HasOrigin(op) {
			t.Fatalf("%s admitted", op)
		}
		_ = x.Status()
	}
	time.Sleep(50 * time.Millisecond) // rounds keep running meanwhile
	if c.calls.Load() != fetches || x.Scans() != scans {
		t.Fatalf("lookups caused work: %d scans, %d fetches", x.Scans()-scans, c.calls.Load()-fetches)
	}
}

// The index never holds more than its outpoint cap: an origin whose scope
// does not fit is refused whole, logged and counted, and is admitted once
// dropping another origin makes room. Its sequence forms, which hold no
// outpoints, stay served.
func TestScopeIndexOutpointCapRefusesWholeOrigins(t *testing.T) {
	c := newIndexContent()
	small, big := testOutpoint(1, 0), testOutpoint(2, 0)
	app(c, small, testOutpoint(10, 0), testOutpoint(11, 0))                                         // holds 1 root + 3 scanned
	app(c, big, testOutpoint(20, 0), testOutpoint(21, 0), testOutpoint(22, 0), testOutpoint(23, 0)) // holds 1 + 5
	x, logs := startIndex(t, c, nil, []string{small, big}, func(cfg *ScopeIndexConfig) {
		cfg.maxOutpoints, cfg.workers = 8, 1 // one worker: scans finish in list order
	})
	waitIndex(t, "the index to warm", func() bool { return x.Status().Warm })
	if st := x.Status(); st.OriginsScanned != 1 || st.OriginsRefused != 1 || st.Outpoints != 3 || st.OutpointsCap != 8 {
		t.Fatalf("at the cap: %+v", st)
	}
	if x.Has(big) || x.Has(testOutpoint(20, 0)) {
		t.Fatal("the refused origin's outpoints are admitted")
	}
	if !x.HasOrigin(big) {
		t.Fatal("the refused origin's sequence forms are refused")
	}
	if !x.Has(testOutpoint(11, 0)) || !x.HasOrigin(small) {
		t.Fatal("the origin that fits is not admitted")
	}
	if !strings.Contains(logs.String(), "does not fit under the index cap") {
		t.Fatalf("refusal not logged: %s", logs.String())
	}
	x.mu.Lock()
	stored := x.stored
	x.mu.Unlock()
	if stored != 4 {
		t.Fatalf("holding %d outpoints, want 4", stored)
	}

	x.SetOrigins([]string{big})
	waitIndex(t, "the refused origin to be admitted once there is room", func() bool { return x.Has(testOutpoint(23, 0)) })
	if x.Has(testOutpoint(10, 0)) || x.HasOrigin(small) {
		t.Fatal("the dropped origin is still admitted")
	}
	if st := x.Status(); !st.Warm || st.OriginsRefused != 0 || st.Outpoints != 5 {
		t.Fatalf("after room was made: %+v", st)
	}
}

// Origins past the origin cap, and entries that are not outpoints, are
// left out, the first logged and counted as refused.
func TestScopeIndexOriginCap(t *testing.T) {
	c := newIndexContent()
	a, b, extra := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0)
	for _, o := range []string{a, b, extra} {
		app(c, o)
	}
	upper := strings.ToUpper(strings.TrimSuffix(a, "_0")) + "_00"
	x, logs := startIndex(t, c, nil, []string{a, "not an outpoint", upper, b, extra}, func(cfg *ScopeIndexConfig) { cfg.maxOrigins = 2 })
	waitIndex(t, "the index to warm", func() bool { return x.Status().Warm })
	if st := x.Status(); st.Origins != 3 || st.OriginsScanned != 2 || st.OriginsRefused != 1 {
		t.Fatalf("status %+v", st)
	}
	if !x.HasOrigin(a) || !x.HasOrigin(b) || x.HasOrigin(extra) || x.Has(extra) {
		t.Fatal("wrong origins admitted")
	}
	if !strings.Contains(logs.String(), "past the cap are refused") {
		t.Fatalf("origin cap not logged: %s", logs.String())
	}
}

// A new list of origins (a sites file reload) adds the new origins' scope
// and removes, and forgets, the dropped ones'.
func TestScopeIndexFollowsTheAllowedOrigins(t *testing.T) {
	c := newIndexContent()
	a, b := testOutpoint(1, 0), testOutpoint(2, 0)
	app(c, a, testOutpoint(10, 0))
	app(c, b, testOutpoint(20, 0))
	x, _ := startIndex(t, c, nil, []string{a}, nil)
	waitIndex(t, "a's scope", func() bool { return x.Status().Warm && x.Has(testOutpoint(10, 0)) })
	if x.Has(b) || x.Has(testOutpoint(20, 0)) || x.HasOrigin(b) {
		t.Fatal("b admitted before it was listed")
	}
	x.SetOrigins([]string{b})
	waitIndex(t, "b's scope in place of a's", func() bool {
		return x.Status().Warm && x.Has(testOutpoint(20, 0)) && !x.Has(testOutpoint(10, 0)) && !x.Has(a) && !x.HasOrigin(a)
	})
	x.scope.mu.Lock()
	_, kept := x.scope.keyOf[a]
	x.scope.mu.Unlock()
	if kept {
		t.Fatal("the dropped origin's scan is still cached")
	}
}

// A tracked origin's new version is admitted with what it references,
// and its earlier versions, and theirs, stay admitted.
func TestScopeIndexFollowsNewVersions(t *testing.T) {
	c := newIndexContent()
	origin, v1, v2 := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0)
	app(c, origin, testOutpoint(10, 0))
	app(c, v1, testOutpoint(11, 0))
	app(c, v2, testOutpoint(12, 0))
	v := &indexVersions{chains: map[string][]string{origin: {origin, v1}}}
	x, _ := startIndex(t, c, v, []string{origin}, nil)
	waitIndex(t, "the scope at v1", func() bool { return x.Status().Warm && x.Has(testOutpoint(11, 0)) })
	if !x.Has(v1) || !x.Has(testOutpoint(10, 0)) || x.Has(v2) || x.Has(testOutpoint(12, 0)) {
		t.Fatal("wrong scope at v1")
	}
	v.extend(origin, v2)
	waitIndex(t, "the new version and its file", func() bool {
		return x.Status().Warm && x.Has(v2) && x.Has(testOutpoint(12, 0))
	})
	for _, op := range []string{origin, v1, testOutpoint(10, 0), testOutpoint(11, 0)} {
		if !x.Has(op) {
			t.Fatalf("%s dropped by the new version", op)
		}
	}
}

// A rollback of a tracked origin's unmined tail drops the scope the
// rolled-back version reached at once, before the new version's rescan
// lands — rather than go on serving it for as long as the rescan takes.
func TestScopeIndexDropsStaleScopeOnPendingRollback(t *testing.T) {
	c := newIndexContent()
	origin, v1, v2 := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0)
	app(c, origin, testOutpoint(10, 0))
	app(c, v1, testOutpoint(11, 0))
	app(c, v2, testOutpoint(12, 0))
	v := &indexVersions{chains: map[string][]string{origin: {origin, v1, v2}}}
	x, logs := startIndex(t, c, v, []string{origin}, nil)
	waitIndex(t, "the scope to warm at v2", func() bool { return x.Status().Warm && x.Has(testOutpoint(12, 0)) })
	if !x.Has(v1) || !x.Has(testOutpoint(11, 0)) || !x.Has(testOutpoint(10, 0)) {
		t.Fatal("did not warm to the full chain's scope")
	}

	// Block the rescan the rollback is about to trigger, then roll v2's
	// unmined link back off the chain: an unmined tail removed, exactly
	// rollbackLocked's pending case. closeHold is also registered as a
	// cleanup so a t.Fatal before the explicit close below still releases
	// the blocked worker, instead of leaving it, and the test's teardown
	// waiting on it, blocked for up to scopeScanTimeout.
	hold := make(chan struct{})
	c.hold = hold
	closeHold := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(closeHold)
	v.rollback(origin, []string{origin, v1})

	waitIndex(t, "the rolled-back version's scope to drop", func() bool { return !x.Has(v2) })
	// Fail closed on everything the dropped scan held, not only v2's own
	// file: the whole held result is dropped, not filtered down to what
	// is still reachable, so even origin's and v1's own files (reachable
	// from roots that remain valid) are refused until the blocked rescan
	// lands.
	if x.Has(testOutpoint(12, 0)) || x.Has(testOutpoint(11, 0)) || x.Has(testOutpoint(10, 0)) {
		t.Fatal("stale scope still admitted after the rollback")
	}
	if !x.Has(origin) || !x.Has(v1) {
		t.Fatal("the new roots are not admitted at once")
	}
	if x.Has(v2) {
		t.Fatal("the rolled-back version is still admitted")
	}
	// The blocked rescan has not reached scope()'s own cache write yet
	// (that happens only once scanScope returns), so the forgotten
	// origin's key must still be absent here.
	x.scope.mu.Lock()
	_, kept := x.scope.keyOf[origin]
	x.scope.mu.Unlock()
	if kept {
		t.Fatal("the rolled-back version's scan cache entry was not forgotten")
	}
	if !strings.Contains(logs.String(), "rolled back") {
		t.Fatalf("rollback not logged: %s", logs.String())
	}

	closeHold()
	waitIndex(t, "the rescan for v1 to land", func() bool { return x.Status().Warm && x.Has(testOutpoint(11, 0)) })
	if !x.Has(testOutpoint(10, 0)) || !x.Has(testOutpoint(11, 0)) {
		t.Fatal("the surviving versions' scope did not come back after the rescan")
	}
	if x.Has(v2) || x.Has(testOutpoint(12, 0)) {
		t.Fatal("the rolled-back version's scope came back")
	}
}

// A best-chain rollback — a deeper reorg where a different fork's version
// replaces the tracked tip outright, sharing no outpoint with the old
// chain — drops the old fork's scope the same way a pending rollback does.
func TestScopeIndexDropsStaleScopeOnBestChainRollback(t *testing.T) {
	c := newIndexContent()
	origin, v1, v2, v1b := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0), testOutpoint(4, 0)
	app(c, origin, testOutpoint(10, 0))
	app(c, v1, testOutpoint(11, 0))
	app(c, v2, testOutpoint(12, 0))
	app(c, v1b, testOutpoint(13, 0))
	v := &indexVersions{chains: map[string][]string{origin: {origin, v1, v2}}}
	x, logs := startIndex(t, c, v, []string{origin}, nil)
	waitIndex(t, "the scope to warm at v2", func() bool { return x.Status().Warm && x.Has(testOutpoint(12, 0)) })

	hold := make(chan struct{})
	c.hold = hold
	closeHold := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(closeHold) // see the pending-rollback test above
	// A different fork's version at the same position wins instead: v1
	// and v2 both lose, and neither outpoint appears in the new chain at
	// all.
	v.rollback(origin, []string{origin, v1b})

	waitIndex(t, "the old fork's scope to drop", func() bool {
		return !x.Has(v1) && !x.Has(v2) && !x.Has(testOutpoint(11, 0)) && !x.Has(testOutpoint(12, 0))
	})
	if x.Has(testOutpoint(10, 0)) {
		t.Fatal("origin's own file stayed admitted instead of failing closed")
	}
	if !x.Has(origin) || !x.Has(v1b) {
		t.Fatal("the new fork's roots are not admitted at once")
	}
	if x.Has(testOutpoint(13, 0)) {
		t.Fatal("the new version's file was admitted before its own scan")
	}

	closeHold()
	waitIndex(t, "the rescan for the new fork to land", func() bool {
		return x.Status().Warm && x.Has(testOutpoint(13, 0))
	})
	if x.Has(v1) || x.Has(v2) || x.Has(testOutpoint(11, 0)) || x.Has(testOutpoint(12, 0)) {
		t.Fatal("the old fork's scope came back after the rescan")
	}
	if !strings.Contains(logs.String(), "rolled back") {
		t.Fatalf("rollback not logged: %s", logs.String())
	}
}

// An incomplete scan (a fetch failed) is counted, and tried again once its
// backoff passes; the retry finds what the failed fetch hid.
func TestScopeIndexRetriesAnIncompleteScan(t *testing.T) {
	c := newIndexContent()
	origin, lib, deep := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0)
	c.set(origin, "<html>"+ref(lib)+"</html>") // lib has no content yet
	c.set(deep, "deep")
	x, _ := newTestIndex(t, c, nil, nil)
	clock := &testClock{t: time.Now()}
	x.now, x.scope.now = clock.Now, clock.Now
	runTestIndex(t, x, []string{origin})
	waitIndex(t, "the first scan", func() bool { return x.Status().Warm })
	if st := x.Status(); st.OriginsIncomplete != 1 || !x.Has(lib) || x.Has(deep) {
		t.Fatalf("after a failed fetch: %+v", st)
	}
	c.set(lib, "<html>"+ref(deep)+"</html>")
	scans := x.Scans()
	time.Sleep(30 * time.Millisecond)
	if x.Scans() != scans {
		t.Fatal("rescanned before the backoff passed")
	}
	clock.add(indexRetryMin + time.Second)
	waitIndex(t, "the retry", func() bool { return x.Has(deep) && x.Status().OriginsIncomplete == 0 })
}

// With no origins at all, the index is warm once Run has built its view.
func TestScopeIndexWithNoOriginsWarmsOnItsFirstRound(t *testing.T) {
	x, _ := newTestIndex(t, newIndexContent(), nil, nil)
	if x.Status().Warm {
		t.Fatal("warm before Run")
	}
	runTestIndex(t, x, nil)
	waitIndex(t, "the first view", func() bool { return x.Status().Warm })
	if st := x.Status(); st.Origins != 0 || st.Outpoints != 0 {
		t.Fatalf("status %+v", st)
	}
}
