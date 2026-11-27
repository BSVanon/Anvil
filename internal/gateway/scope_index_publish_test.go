package gateway

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// blockingRoundVersions lets a test stop a round in a later origin's Latest
// after an earlier origin's narrowing has already been applied.
type blockingRoundVersions struct {
	mu      sync.Mutex
	chains  map[string][]string
	block   string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingRoundVersions(chains map[string][]string) *blockingRoundVersions {
	v := &blockingRoundVersions{chains: make(map[string][]string, len(chains))}
	for origin, chain := range chains {
		v.chains[origin] = append([]string(nil), chain...)
	}
	return v
}

func (v *blockingRoundVersions) Latest(origin string) (string, error) {
	v.mu.Lock()
	chain := append([]string(nil), v.chains[origin]...)
	blocked := origin == v.block
	entered, release := v.entered, v.release
	v.mu.Unlock()
	if blocked {
		v.once.Do(func() { close(entered) })
		<-release
	}
	if len(chain) == 0 {
		return origin, nil
	}
	return chain[len(chain)-1], nil
}

func (v *blockingRoundVersions) At(origin string, seq int) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if chain := v.chains[origin]; seq >= 0 && seq < len(chain) {
		return chain[seq], nil
	}
	return "", fmt.Errorf("no version %d", seq)
}

func (v *blockingRoundVersions) History(origin string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.chains[origin]...)
}

func (v *blockingRoundVersions) setChain(origin string, chain []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.chains[origin] = append([]string(nil), chain...)
}

func (v *blockingRoundVersions) blockOn(origin string) (<-chan struct{}, chan struct{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.block = origin
	v.entered = make(chan struct{})
	v.release = make(chan struct{})
	v.once = sync.Once{}
	return v.entered, v.release
}

func newRoundIndex(t *testing.T, chains map[string][]string, origins []string, maxOutpoints int) (*ScopeIndex, *blockingRoundVersions) {
	t.Helper()
	versions := newBlockingRoundVersions(chains)
	x, _ := newTestIndex(t, newIndexContent(), versions, func(cfg *ScopeIndexConfig) {
		cfg.versionPoll = time.Hour
		if maxOutpoints != 0 {
			cfg.maxOutpoints = maxOutpoints
		}
	})
	x.SetOrigins(origins)
	x.round(context.Background())
	return x, versions
}

func landRoundResult(t *testing.T, x *ScopeIndex, origin string, refs ...string) {
	t.Helper()
	x.mu.Lock()
	e := x.entries[origin]
	latest := e.latest
	roots := append([]string(nil), e.roots...)
	x.mu.Unlock()
	set := make(map[string]struct{}, len(roots)+len(refs))
	for _, outpoint := range append(roots, refs...) {
		set[outpoint] = struct{}{}
	}
	x.finish(indexJob{origin: origin, latest: latest}, &scopeResult{set: set, complete: true})
	x.round(context.Background())
}

func makeDue(x *ScopeIndex, origins ...string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, origin := range origins {
		x.entries[origin].nextPoll = time.Time{}
	}
}

func startBlockedRound(t *testing.T, x *ScopeIndex, versions *blockingRoundVersions, blocked string) func() {
	t.Helper()
	entered, release := versions.blockOn(blocked)
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.round(context.Background())
	}()
	var once sync.Once
	finish := func() {
		once.Do(func() {
			close(release)
			<-done
		})
	}
	t.Cleanup(finish)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("later origin did not block in Latest")
	}
	return finish
}

func TestScopeIndexPublishesRollbackDropBeforeLaterPollReturns(t *testing.T) {
	a, v1, v2 := testOutpoint(1, 0), testOutpoint(2, 0), testOutpoint(3, 0)
	b, stale := testOutpoint(4, 0), testOutpoint(20, 0)
	x, versions := newRoundIndex(t, map[string][]string{a: {a, v1, v2}, b: {b}}, []string{a, b}, 0)
	landRoundResult(t, x, a, stale)
	versions.setChain(a, []string{a, v1})
	makeDue(x, a, b)
	finish := startBlockedRound(t, x, versions, b)

	if x.Has(v2) || x.Has(stale) {
		t.Fatal("rolled-back roots or held scope remained published during a later poll")
	}
	if !x.Has(a) || !x.Has(v1) {
		t.Fatal("rollback did not publish its surviving roots before a later poll returned")
	}
	finish()
}

func TestScopeIndexPublishesWindowDropBeforeLaterPollReturns(t *testing.T) {
	a, b := testOutpoint(30, 0), testOutpoint(31, 0)
	history := []string{a}
	for i := 1; i <= scopeMaxVersionRoots+2; i++ {
		history = append(history, testOutpoint(100+i, 0))
	}
	v1 := history[1]
	v500, v501, v502 := history[scopeMaxVersionRoots], history[scopeMaxVersionRoots+1], history[scopeMaxVersionRoots+2]
	stale := testOutpoint(20_000, 0)
	x, versions := newRoundIndex(t, map[string][]string{a: history[:scopeMaxVersionRoots+1], b: {b}}, []string{a, b}, 0)
	landRoundResult(t, x, a, stale)

	versions.setChain(a, history[:scopeMaxVersionRoots+2])
	makeDue(x, a)
	x.round(context.Background())
	if !x.Has(v1) || !x.Has(v500) || !x.Has(v501) || !x.Has(stale) {
		t.Fatal("fixture did not keep the v500 scan while all of its roots remained")
	}

	versions.setChain(a, history)
	makeDue(x, a, b)
	finish := startBlockedRound(t, x, versions, b)
	if x.Has(v1) || x.Has(stale) {
		t.Fatal("roots outside the version window or their held scope remained published during a later poll")
	}
	if !x.Has(a) || !x.Has(v500) || !x.Has(v501) || !x.Has(v502) {
		t.Fatal("window change did not publish its current roots before a later poll returned")
	}
	finish()
}

func TestScopeIndexPublishesRemovedRootBeforeLaterPollReturns(t *testing.T) {
	a, v1, v2 := testOutpoint(40, 0), testOutpoint(41, 0), testOutpoint(42, 0)
	b := testOutpoint(43, 0)
	x, versions := newRoundIndex(t, map[string][]string{a: {a, v1, v2}, b: {b}}, []string{a, b}, 0)
	versions.setChain(a, []string{a, v1})
	makeDue(x, a, b)
	finish := startBlockedRound(t, x, versions, b)

	if x.Has(v2) {
		t.Fatal("removed version root remained published during a later poll")
	}
	if !x.Has(a) || !x.Has(v1) {
		t.Fatal("version change did not publish its surviving roots before a later poll returned")
	}
	finish()
}

func TestScopeIndexSyncPublishesRemovedOriginBeforeLaterPollReturns(t *testing.T) {
	removed, a, b := testOutpoint(50, 0), testOutpoint(51, 0), testOutpoint(52, 0)
	x, versions := newRoundIndex(t, map[string][]string{removed: {removed}, a: {a}, b: {b}}, []string{removed, a, b}, 0)
	// Record the changed list as SetOrigins does, without its earlier public
	// view swap, so this regression isolates sync's entry-removal path.
	x.mu.Lock()
	x.want = []string{a, b}
	x.dirty = true
	x.entries[a].nextPoll = time.Time{}
	x.entries[b].nextPoll = time.Time{}
	x.mu.Unlock()
	finish := startBlockedRound(t, x, versions, b)

	if x.Has(removed) || x.HasOrigin(removed) {
		t.Fatal("removed origin remained published during a later poll")
	}
	finish()
}

func TestScopeIndexPublishesPollCapRefusalBeforeLaterPollReturns(t *testing.T) {
	a, v1, v2 := testOutpoint(60, 0), testOutpoint(61, 0), testOutpoint(62, 0)
	b := testOutpoint(63, 0)
	x, versions := newRoundIndex(t, map[string][]string{a: {a, v1}, b: {b}}, []string{a, b}, 3)
	versions.setChain(a, []string{a, v1, v2})
	makeDue(x, a, b)
	finish := startBlockedRound(t, x, versions, b)

	if x.Has(a) || x.Has(v1) {
		t.Fatal("poll cap refusal left the origin's old roots published during a later poll")
	}
	if !x.HasOrigin(a) {
		t.Fatal("poll cap refusal removed the origin's sequence admission")
	}
	finish()
}

func TestScopeIndexPublishesFinishCapRefusalBeforeLaterPollReturns(t *testing.T) {
	a, b := testOutpoint(70, 0), testOutpoint(71, 0)
	ref := testOutpoint(72, 0)
	x, versions := newRoundIndex(t, map[string][]string{a: {a}, b: {b}}, []string{a, b}, 3)
	makeDue(x, a, b)
	finish := startBlockedRound(t, x, versions, b)
	x.finish(indexJob{origin: a, latest: a}, &scopeResult{
		set:      map[string]struct{}{a: {}, ref: {}},
		complete: true,
	})

	if x.Has(a) {
		t.Fatal("finished-scan cap refusal left the origin's old roots published during a later poll")
	}
	if !x.HasOrigin(a) {
		t.Fatal("finished-scan cap refusal removed the origin's sequence admission")
	}
	finish()
}
