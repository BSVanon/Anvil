package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

func TestSiteLimitsFileRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), siteLimitsFileName)
	domain := sitesfile.Entry{Kind: "domain", Value: "site.example"}
	origin := sitesfile.Entry{Kind: "origin", Value: testOutpoint(9000, 0)}
	if err := SetSiteLimits(path, domain, SiteScopeLimits{MaxDepth: intPtr(8), MaxBytes: int64Ptr(64 << 20)}); err != nil {
		t.Fatal(err)
	}
	if err := SetSiteLimits(path, origin, SiteScopeLimits{MaxOutpoints: intPtr(5000)}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSiteLimits(path)
	if err != nil {
		t.Fatal(err)
	}
	if limits := got[siteLimitKey(domain)]; limits.MaxDepth == nil || *limits.MaxDepth != 8 || limits.MaxBytes == nil || *limits.MaxBytes != 64<<20 {
		t.Fatalf("domain limits = %#v", limits)
	}
	if limits := got[siteLimitKey(origin)]; limits.MaxOutpoints == nil || *limits.MaxOutpoints != 5000 {
		t.Fatalf("origin limits = %#v", limits)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("mode = %v, %v", info, err)
	}
	removed, err := RemoveSiteLimits(path, domain)
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	got, err = ReadSiteLimits(path)
	if err != nil || len(got) != 1 || got[siteLimitKey(origin)].MaxOutpoints == nil {
		t.Fatalf("after remove = %#v, %v", got, err)
	}
}

func TestSiteLimitsFileRejectsMalformedLinesWithBoundedErrors(t *testing.T) {
	longField := strings.Repeat("private-value-", 400)
	for _, line := range []string{
		"domain site.example max_depth\n",
		"domain invalid_domain max_depth 4\n",
		"domain site.example " + longField + " 1\n",
		"domain site.example max_depth nope\n",
		"domain site.example max_outpoints 200001\n",
	} {
		path := filepath.Join(t.TempDir(), siteLimitsFileName)
		if err := os.WriteFile(path, []byte(line), 0640); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSiteLimits(path); err == nil {
			t.Fatalf("accepted malformed line %q", line)
		} else if len(err.Error()) > 64 || strings.Contains(err.Error(), longField) {
			t.Fatalf("unbounded parse error (%d bytes): %q", len(err.Error()), err)
		}
	}
}

func TestScopeIndexLimitsResolveDomainAliasesAsOneCompleteTriple(t *testing.T) {
	origin := testOutpoint(9600, 0)
	dir := t.TempDir()
	sitesPath := filepath.Join(dir, "sites.conf")
	if err := os.WriteFile(sitesPath, []byte("domain a.example\ndomain b.example\n"), 0640); err != nil {
		t.Fatal(err)
	}
	allow := NewAllowlist(sitesPath, "", slog.Default())
	resolver := NewResolver(ResolverConfig{})
	resolver.lookup = hostTXT{"a.example": origin, "b.example": origin}
	policy := NewPolicy(allow, resolver)
	policy.SetSiteLimits(map[string]SiteScopeLimits{
		siteLimitKey(sitesfile.Entry{Kind: "domain", Value: "a.example"}): {MaxDepth: intPtr(16), MaxOutpoints: intPtr(100)},
		siteLimitKey(sitesfile.Entry{Kind: "domain", Value: "b.example"}): {MaxDepth: intPtr(1), MaxOutpoints: intPtr(200000)},
	})
	snap := allow.Snapshot()
	origins, _, domainOrigins := policy.PinnedTrackedOriginsFor(context.Background(), snap, 10)
	if len(origins) != 1 || origins[0] != origin || domainOrigins["a.example"] != origin || domainOrigins["b.example"] != origin {
		t.Fatalf("resolved origins=%v domains=%v", origins, domainOrigins)
	}
	base := ScopeLimits{MaxDepth: 4, MaxOutpoints: 2000, MaxBytes: 32 << 20}
	got := policy.ScopeLimitsFor(snap, domainOrigins, base)[origin]
	want := ScopeLimits{MaxDepth: 1, MaxOutpoints: 200000, MaxBytes: base.MaxBytes}
	if got != want {
		t.Fatalf("index limits = %+v, want B's complete triple %+v", got, want)
	}
}

func TestPerSiteOutpointLimitAndCacheKey(t *testing.T) {
	originA, originB := testOutpoint(9100, 0), testOutpoint(9200, 0)
	g := newGraphContent()
	childrenA, childrenB := make([]string, 110), make([]string, 110)
	var bodyA, bodyB strings.Builder
	for i := range childrenA {
		childrenA[i], childrenB[i] = testOutpoint(9300+i, 0), testOutpoint(9500+i, 0)
		bodyA.WriteString(ref(childrenA[i]))
		bodyB.WriteString(ref(childrenB[i]))
		g.set(childrenA[i], "a")
		g.set(childrenB[i], "b")
	}
	g.set(originA, bodyA.String())
	g.set(originB, bodyB.String())
	dir := t.TempDir()
	sitesPath := filepath.Join(dir, "sites.conf")
	if err := os.WriteFile(sitesPath, []byte("domain a.example\ndomain b.example\n"), 0640); err != nil {
		t.Fatal(err)
	}
	allow := NewAllowlist(sitesPath, "", slog.Default())
	resolver := NewResolver(ResolverConfig{})
	resolver.lookup = hostTXT{"a.example": originA, "b.example": originB}
	p := NewPolicy(allow, resolver)
	p.SetSiteLimits(map[string]SiteScopeLimits{siteLimitKey(sitesfile.Entry{Kind: "domain", Value: "a.example"}): {MaxOutpoints: intPtr(200)}})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, ContentScope: "site", ScopeLimits: ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 32 << 20}})
	request := func(host, target string) int {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/content/"+target, nil)
		r.Host = host
		w := httptest.NewRecorder()
		sh.ServeHTTP(w, r)
		return w.Code
	}
	if got := request("a.example", childrenA[105]); got != http.StatusOK {
		t.Fatalf("overridden site = %d", got)
	}
	if got := request("b.example", childrenB[105]); got != http.StatusNotFound {
		t.Fatalf("node-limited site = %d", got)
	}
	p.SetSiteLimits(map[string]SiteScopeLimits{
		siteLimitKey(sitesfile.Entry{Kind: "domain", Value: "a.example"}): {MaxOutpoints: intPtr(200)},
		siteLimitKey(sitesfile.Entry{Kind: "domain", Value: "b.example"}): {MaxOutpoints: intPtr(200)},
	})
	if got := request("b.example", childrenB[105]); got != http.StatusOK {
		t.Fatalf("changed override = %d", got)
	}
	g.mu.Lock()
	calls := g.calls[originB]
	g.mu.Unlock()
	if calls != 2 {
		t.Fatalf("origin rescans = %d, want 2", calls)
	}
}

func TestScopeIndexPerOriginLimitRescansOnlyChangedOrigin(t *testing.T) {
	c := newIndexContent()
	originA, originB := testOutpoint(9700, 0), testOutpoint(9800, 0)
	filesA, filesB := make([]string, 110), make([]string, 110)
	for i := range filesA {
		filesA[i], filesB[i] = testOutpoint(9900+i, 0), testOutpoint(10100+i, 0)
	}
	app(c, originA, filesA...)
	app(c, originB, filesB...)
	x, _ := newTestIndex(t, c, DefaultVersions{}, func(cfg *ScopeIndexConfig) {
		cfg.ScopeLimits = ScopeLimits{MaxDepth: 4, MaxOutpoints: 100, MaxBytes: 32 << 20}
	})
	runTestIndex(t, x, []string{originA, originB})
	waitIndex(t, "node-limited scopes", func() bool { return x.Status().OriginsScanned == 2 })
	if x.Has(filesA[105]) || x.Has(filesB[105]) {
		t.Fatal("node-limited index admitted an outpoint past the cap")
	}
	before := x.Scans()
	x.SetLimits(map[string]ScopeLimits{originA: {MaxDepth: 4, MaxOutpoints: 200, MaxBytes: 32 << 20}})
	waitIndex(t, "overridden scope", func() bool { return x.Has(filesA[105]) })
	if x.Has(filesB[105]) {
		t.Fatal("one origin's override changed another origin")
	}
	if x.Scans() <= before {
		t.Fatal("changing limits did not rescan the origin")
	}
}
