package gateway

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestScopeTruncationKindsAndCachedWarning(t *testing.T) {
	tests := []struct {
		name   string
		limits ScopeLimits
		build  func(*graphContent) string
		want   string
	}{
		{name: "outpoints", limits: ScopeLimits{MaxDepth: 4, MaxOutpoints: 3, MaxBytes: 1 << 20}, want: "outpoints", build: func(g *graphContent) string {
			root := testOutpoint(10000, 0)
			children := []string{testOutpoint(10001, 0), testOutpoint(10002, 0), testOutpoint(10003, 0)}
			g.set(root, ref(children[0])+ref(children[1])+ref(children[2]))
			for _, child := range children {
				g.set(child, "leaf")
			}
			return root
		}},
		{name: "bytes", limits: ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 10}, want: "bytes", build: func(g *graphContent) string {
			root, child := testOutpoint(10100, 0), testOutpoint(10101, 0)
			g.set(root, ref(child))
			g.set(child, "leaf")
			return root
		}},
		{name: "depth", limits: ScopeLimits{MaxDepth: 1, MaxOutpoints: 100, MaxBytes: 1 << 20}, want: "depth", build: func(g *graphContent) string {
			root, child := testOutpoint(10200, 0), testOutpoint(10201, 0)
			g.set(root, ref(child))
			g.set(child, "leaf")
			return root
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGraphContent()
			root := tc.build(g)
			var logs bytes.Buffer
			counters := &Counters{}
			cache := newScopeCache(g)
			cache.logger = slog.New(slog.NewTextHandler(&logs, nil))
			cache.counters = counters
			first := cache.scopeWithLimits(context.Background(), root, root, tc.limits)
			second := cache.scopeWithLimits(context.Background(), root, root, tc.limits)
			if !first.truncatedBy[tc.want] || first != second || !first.complete {
				t.Fatalf("result = %#v, cached=%v", first.truncatedBy, first == second)
			}
			if got := strings.Count(logs.String(), "gateway content scope truncated"); got != 1 {
				t.Fatalf("warnings = %d: %s", got, logs.String())
			}
			if got := counters.ScopeTruncated.Load(); got != 1 {
				t.Fatalf("scope_truncated = %d", got)
			}
		})
	}
}

func TestScopeUnderLimitsIsNotTruncated(t *testing.T) {
	g := newGraphContent()
	root, child := testOutpoint(10300, 0), testOutpoint(10301, 0)
	g.set(root, ref(child))
	g.set(child, "leaf")
	result := scanScope(context.Background(), g, root, root, ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 1 << 20}, scopeScanOptions{})
	if len(result.truncatedBy) != 0 || result.bytesFetched == 0 {
		t.Fatalf("truncated = %#v, bytes = %d", result.truncatedBy, result.bytesFetched)
	}
}

func TestScopeRootExpanderHook(t *testing.T) {
	g := newGraphContent()
	root, child := testOutpoint(10400, 0), testOutpoint(10401, 0)
	g.set(root, "root without a normal reference")
	g.set(child, "expanded")
	result := scanScope(context.Background(), g, root, root, defaultScopeLimits, scopeScanOptions{rootExpander: func(contentType string, data []byte) []string {
		if contentType != "text/html" || len(data) == 0 {
			t.Fatal("root bytes were not supplied to expander")
		}
		return []string{child}
	}})
	if !result.has(child) {
		t.Fatal("root expander outpoint was not added")
	}
}

func TestScopeIndexLateCountersCountCachedTruncationExactlyOnce(t *testing.T) {
	g := newGraphContent()
	root := testOutpoint(10500, 0)
	children := []string{testOutpoint(10501, 0), testOutpoint(10502, 0), testOutpoint(10503, 0)}
	g.set(root, ref(children[0])+ref(children[1])+ref(children[2]))
	for _, child := range children {
		g.set(child, "leaf")
	}
	var logs bytes.Buffer
	x := NewScopeIndex(ScopeIndexConfig{Content: g, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	result := x.scope.scopeWithLimits(context.Background(), root, root, ScopeLimits{MaxDepth: 4, MaxOutpoints: 3, MaxBytes: 1 << 20})
	if !result.truncatedBy["outpoints"] {
		t.Fatalf("truncated = %#v", result.truncatedBy)
	}
	counters := &Counters{}
	x.SetScopeObservability(counters, nil)
	x.SetScopeObservability(counters, nil)
	if got := counters.ScopeTruncated.Load(); got != 1 {
		t.Fatalf("scope_truncated = %d, want 1", got)
	}
}

func TestEvictedTruncationKeyWarnsAndCountsAgain(t *testing.T) {
	g := newGraphContent()
	root := testOutpoint(10600, 0)
	g.set(root, ref(testOutpoint(10601, 0))+ref(testOutpoint(10602, 0))+ref(testOutpoint(10603, 0)))
	limits := ScopeLimits{MaxDepth: 4, MaxOutpoints: 3, MaxBytes: 1 << 20}
	var logs bytes.Buffer
	counters := &Counters{}
	cache := newScopeCache(g)
	cache.logger = slog.New(slog.NewTextHandler(&logs, nil))
	cache.counters = counters

	cache.scopeWithLimits(context.Background(), root, root, limits)
	cache.forgetKey(root, root, limits)
	cache.mu.Lock()
	if len(cache.warned) != 0 || len(cache.counted) != 0 {
		t.Fatalf("after eviction: warned=%d counted=%d", len(cache.warned), len(cache.counted))
	}
	cache.mu.Unlock()
	cache.scopeWithLimits(context.Background(), root, root, limits)

	if got := strings.Count(logs.String(), "gateway content scope truncated"); got != 2 {
		t.Fatalf("warnings = %d, want 2: %s", got, logs.String())
	}
	if got := counters.ScopeTruncated.Load(); got != 2 {
		t.Fatalf("scope_truncated = %d, want 2", got)
	}
}

func TestScopeIndexLimitChurnBoundsObservabilityKeys(t *testing.T) {
	g := newGraphContent()
	root := testOutpoint(10700, 0)
	g.set(root, ref(testOutpoint(10701, 0))+ref(testOutpoint(10702, 0))+ref(testOutpoint(10703, 0)))
	x := NewScopeIndex(ScopeIndexConfig{Content: g, Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), Counters: &Counters{}})
	for i := 0; i < 32; i++ {
		limits := ScopeLimits{MaxDepth: 4, MaxOutpoints: 3, MaxBytes: 1<<20 + int64(i)}
		x.SetLimits(map[string]ScopeLimits{root: limits})
		x.scope.scopeWithLimits(context.Background(), root, root, limits)
		x.scope.mu.Lock()
		live, warned, counted := len(x.scope.byKey), len(x.scope.warned), len(x.scope.counted)
		x.scope.mu.Unlock()
		if live != 1 || warned > live || counted > live {
			t.Fatalf("iteration %d: live=%d warned=%d counted=%d", i, live, warned, counted)
		}
	}
}
