package gateway

import (
	"context"
	"testing"
	"time"
)

func versionRootLimitFixture(olderCount int) (string, string, string, []string, *graphContent) {
	origin := testOutpoint(12000, 0)
	child := testOutpoint(12300, 0)
	chain := []string{origin}
	g := newGraphContent()
	g.set(origin, ref(child))
	g.set(child, "child")
	for i := 0; i < olderCount; i++ {
		older := testOutpoint(12001+i, 0)
		chain = append(chain, older)
		g.set(older, "older version")
	}
	latest := testOutpoint(12200, 0)
	chain = append(chain, latest)
	g.set(latest, "latest version")
	return origin, latest, child, chain, g
}

func assertVersionRootsBounded(t *testing.T, result *scopeResult, g *graphContent, origin, latest, child string) {
	t.Helper()
	if len(result.set) > 100 {
		t.Fatalf("scope size = %d, want <= 100", len(result.set))
	}
	if !result.has(origin) || !result.has(latest) || !result.has(child) {
		t.Fatalf("primary frontier: origin=%v latest=%v child=%v", result.has(origin), result.has(latest), result.has(child))
	}
	if !result.truncatedBy["outpoints"] {
		t.Fatalf("truncated = %#v", result.truncatedBy)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.calls[origin] == 0 || g.calls[latest] == 0 {
		t.Fatalf("primary fetches: origin=%d latest=%d", g.calls[origin], g.calls[latest])
	}
}

func TestSiteScopeCacheBoundsOlderVersionRoots(t *testing.T) {
	origin, latest, child, chain, g := versionRootLimitFixture(98)
	cache := newScopeCache(g)
	cache.history = func(string) []string { return append([]string(nil), chain...) }
	limits := ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 32 << 20}
	first := cache.scopeWithLimits(context.Background(), origin, latest, limits)
	second := cache.scopeWithLimits(context.Background(), origin, latest, limits)
	assertVersionRootsBounded(t, first, g, origin, latest, child)
	if first != second {
		t.Fatal("bounded version-root result was not cached")
	}
}

func TestScopeIndexBoundsOlderVersionRoots(t *testing.T) {
	origin, latest, child, chain, g := versionRootLimitFixture(98)
	versions := &indexVersions{chains: map[string][]string{origin: chain}}
	x, _ := newTestIndex(t, g, versions, func(cfg *ScopeIndexConfig) {
		cfg.ScopeLimits = ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 32 << 20}
	})
	x.SetOrigins([]string{origin})
	now := time.Now()
	due := x.sync(now)
	if len(due) != 1 {
		t.Fatalf("poll jobs = %d", len(due))
	}
	x.poll(due[0], now)
	limits := x.limitsFor(origin)
	result := x.scope.scopeWithLimits(context.Background(), origin, latest, limits)
	x.finish(indexJob{origin: origin, latest: latest, limits: limits}, result)
	x.mu.Lock()
	x.publish()
	view := x.view.Load()
	x.mu.Unlock()
	assertVersionRootsBounded(t, result, g, origin, latest, child)
	if len(view.outpoints) > 100 || !x.Has(origin) || !x.Has(latest) || !x.Has(child) {
		t.Fatalf("published scope size=%d origin=%v latest=%v child=%v", len(view.outpoints), x.Has(origin), x.Has(latest), x.Has(child))
	}
}

func TestScanScopeScansEveryOlderRootWithBudgetToSpare(t *testing.T) {
	origin, latest, child, chain, g := versionRootLimitFixture(3)
	older := chain[1 : len(chain)-1]
	result := scanScope(context.Background(), g, origin, latest, ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 32 << 20}, scopeScanOptions{}, older...)
	if len(result.truncatedBy) != 0 || !result.has(child) {
		t.Fatalf("truncated=%v child=%v", result.truncatedBy, result.has(child))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, root := range older {
		if !result.has(root) || g.calls[root] == 0 {
			t.Fatalf("older root %s: admitted=%v fetches=%d", root, result.has(root), g.calls[root])
		}
	}
}
