package gateway

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
)

type movingVersionResolver struct {
	mu       sync.Mutex
	current  map[string]content.VersionLocation
	sequence map[string]map[int]content.VersionLocation
}

func newMovingVersionResolver() *movingVersionResolver {
	return &movingVersionResolver{current: make(map[string]content.VersionLocation), sequence: make(map[string]map[int]content.VersionLocation)}
}

func (v *movingVersionResolver) Latest(origin string) (string, error) { return origin, nil }
func (v *movingVersionResolver) At(origin string, seq int) (string, error) {
	resolved, err := v.ResolveVersionAt(origin, seq)
	return resolved.Outpoint, err
}
func (v *movingVersionResolver) History(origin string) []string { return []string{origin} }
func (v *movingVersionResolver) ResolveVersion(origin string, seq int) (string, string, bool, error) {
	resolved, err := v.ResolveVersionAt(origin, seq)
	return resolved.Outpoint, resolved.ContentOutpoint, resolved.Pending, err
}
func (v *movingVersionResolver) ResolveVersionAt(locator string, seq int) (content.VersionLocation, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if seq == -1 {
		resolved, ok := v.current[locator]
		if !ok {
			return content.VersionLocation{}, content.ErrNotTracked
		}
		return resolved, nil
	}
	resolved, ok := v.sequence[locator][seq]
	if !ok {
		return content.VersionLocation{}, content.ErrNoVersion
	}
	return resolved, nil
}
func (v *movingVersionResolver) set(locator string, seq int, outpoint string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	resolved := content.VersionLocation{Origin: locator, Outpoint: outpoint, ContentOutpoint: outpoint, Seq: seq}
	v.current[locator] = resolved
	if v.sequence[locator] == nil {
		v.sequence[locator] = make(map[int]content.VersionLocation)
	}
	v.sequence[locator][seq] = resolved
}

func assertVersionedReferenceSuffix(t *testing.T, suffix string, seq int) {
	t.Helper()
	root, base, resolved := testOutpoint(10900, 0), testOutpoint(10901, 0), testOutpoint(10902, 0)
	g := newGraphContent()
	g.set(root, ref(base)+suffix)
	g.set(base, "base")
	g.set(resolved, "resolved version")
	versions := newMovingVersionResolver()
	versions.set(base, 2, resolved)
	result := scanScope(context.Background(), g, root, root, defaultScopeLimits, scopeScanOptions{resolver: versions})
	if !result.has(base) || !result.has(resolved) || len(result.follows) != 1 || result.follows[0].seq != seq {
		t.Fatalf("suffix %q: base=%v resolved=%v follows=%#v", suffix, result.has(base), result.has(resolved), result.follows)
	}
}

func TestVersionedReferenceQueryLatestSuffix(t *testing.T) {
	assertVersionedReferenceSuffix(t, "?seq=-1", -1)
}

func TestVersionedReferenceColonLatestSuffix(t *testing.T) {
	assertVersionedReferenceSuffix(t, ":-1", -1)
}

func TestVersionedReferenceExplicitSequenceSuffix(t *testing.T) {
	assertVersionedReferenceSuffix(t, "?seq=2", 2)
}

func TestVersionedReferencesFollowAndRefreshSiteCache(t *testing.T) {
	site, tracked := testOutpoint(11000, 0), testOutpoint(11001, 0)
	v2, v3 := testOutpoint(11002, 0), testOutpoint(11003, 0)
	asset2, asset3 := testOutpoint(11004, 0), testOutpoint(11005, 0)
	g := newGraphContent()
	g.set(site, ref(tracked)+"?seq=-1 "+ref(tracked)+":-1 "+ref(tracked)+"?seq=2")
	g.set(tracked, "base")
	g.set(v2, ref(asset2))
	g.set(v3, ref(asset3))
	g.set(asset2, "two")
	g.set(asset3, "three")
	versions := newMovingVersionResolver()
	versions.set(tracked, 2, v2)
	p, _, _ := newTestPolicy(t, "origin "+site+"\n", &fakeTXTLookup{records: []string{"ordfs=" + site}})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, Versions: versions, ContentScope: "site"})
	clock := &testClock{t: time.Now()}
	sh.scope.now = clock.Now
	request := func(target string) int {
		r := httptest.NewRequest("GET", "http://site.example/content/"+target, nil)
		r.Host = "site.example"
		w := httptest.NewRecorder()
		sh.ServeHTTP(w, r)
		return w.Code
	}
	for _, target := range []string{v2, asset2} {
		if got := request(target); got != 200 {
			t.Fatalf("%s = %d", target, got)
		}
	}
	versions.set(tracked, 3, v3)
	clock.add(scopeIncompleteCacheTTL + time.Second)
	if got := request(asset3); got != 200 {
		t.Fatalf("refreshed asset = %d", got)
	}
	if !sh.scope.scope(context.Background(), site, site).has(v3) {
		t.Fatal("refreshed version content is absent")
	}
}

func TestVersionedReferenceUntrackedAddsNoFollowAndStaysComplete(t *testing.T) {
	root, untracked := testOutpoint(11100, 0), testOutpoint(11101, 0)
	g := newGraphContent()
	g.set(root, ref(untracked)+"?seq=-1")
	g.set(untracked, "base")
	result := scanScope(context.Background(), g, root, root, defaultScopeLimits, scopeScanOptions{resolver: newMovingVersionResolver()})
	if !result.complete || len(result.follows) != 0 || !result.has(untracked) {
		t.Fatalf("complete=%v follows=%v base=%v", result.complete, result.follows, result.has(untracked))
	}
	if _, _, _, err := newMovingVersionResolver().ResolveVersion(untracked, -1); !errors.Is(err, content.ErrNotTracked) {
		t.Fatalf("untracked error = %v", err)
	}
}

func TestVersionedReferencesRefreshScopeIndex(t *testing.T) {
	site, tracked := testOutpoint(11200, 0), testOutpoint(11201, 0)
	v2, v3 := testOutpoint(11202, 0), testOutpoint(11203, 0)
	asset2, asset3 := testOutpoint(11204, 0), testOutpoint(11205, 0)
	g := newGraphContent()
	g.set(site, ref(tracked)+"?seq=-1")
	g.set(tracked, "base")
	g.set(v2, ref(asset2))
	g.set(v3, ref(asset3))
	g.set(asset2, "two")
	g.set(asset3, "three")
	versions := newMovingVersionResolver()
	versions.set(tracked, 2, v2)
	x, _ := newTestIndex(t, g, versions, nil)
	clock := &testClock{t: time.Now()}
	x.now = clock.Now
	runTestIndex(t, x, []string{site})
	waitIndex(t, "version 2 asset", func() bool { return x.Has(v2) && x.Has(asset2) })
	versions.set(tracked, 3, v3)
	clock.add(scopeIncompleteCacheTTL + time.Second)
	x.wake()
	waitIndex(t, "version 3 asset", func() bool { return x.Has(v3) && x.Has(asset3) })
}
