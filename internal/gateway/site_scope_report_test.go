package gateway

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

type scopeReportVersions struct {
	latest  string
	history []string
}

func (v scopeReportVersions) Latest(string) (string, error) { return v.latest, nil }
func (v scopeReportVersions) At(origin string, seq int) (string, error) {
	if seq == 0 {
		return origin, nil
	}
	return "", errors.New("not tracked")
}
func (v scopeReportVersions) History(string) []string { return append([]string(nil), v.history...) }

func TestSiteScopeReportResolvedScopeAndLimits(t *testing.T) {
	origin := testOutpoint(960, 0)
	latest := testOutpoint(961, 0)
	child := testOutpoint(962, 0)
	g := newGraphContent()
	g.set(origin, "<html>origin</html>")
	g.set(latest, "<html>"+ref(child)+"</html>")
	g.set(child, "<html>leaf</html>")
	p, _, _ := newTestPolicy(t, "domain report.example\n", &fakeTXTLookup{records: []string{"ordfs=" + origin}})
	entry, err := sitesfile.ParseEntry("report.example")
	if err != nil {
		t.Fatal(err)
	}
	depth := 7
	p.SetSiteLimits(map[string]SiteScopeLimits{siteLimitKey(entry): {MaxDepth: &depth}})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, Versions: scopeReportVersions{
		latest: latest, history: []string{origin, latest},
	}, ContentScope: "site"})

	report, err := sh.ScopeReport(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if report.Origin != origin || report.Latest != latest || report.Pinned || report.Limits.Source != "site" || report.Limits.MaxDepth != depth {
		t.Fatalf("report = %#v", report)
	}
	if !reflect.DeepEqual(report.Versions, []string{origin, latest}) {
		t.Fatalf("versions = %#v", report.Versions)
	}
	if report.Scope.State != "complete" || len(report.Scope.TruncatedBy) != 0 || report.Scope.Total != len(report.Scope.Outpoints) {
		t.Fatalf("scope = %#v", report.Scope)
	}
	if !reflect.DeepEqual(report.Scope.Outpoints, []string{origin, latest, child}) {
		t.Fatalf("outpoints = %#v", report.Scope.Outpoints)
	}
}

func TestSiteScopeReportEntryFailures(t *testing.T) {
	origin := testOutpoint(970, 0)
	g := newGraphContent()
	g.set(origin, "<html></html>")
	p, _, _ := newTestPolicy(t, "domain unresolved.example\n", &fakeTXTLookup{})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, ContentScope: "site"})
	unresolved, _ := sitesfile.ParseEntry("unresolved.example")
	if _, err := sh.ScopeReport(context.Background(), unresolved, time.Second); !errors.Is(err, ErrSiteUnresolved) {
		t.Fatalf("unresolved error = %v", err)
	}
	unknown, _ := sitesfile.ParseEntry("unknown.example")
	if _, err := sh.ScopeReport(context.Background(), unknown, time.Second); !errors.Is(err, ErrSiteUnknown) {
		t.Fatalf("unknown error = %v", err)
	}
}

func TestSiteScopeReportVersionsPinAndUntrackedOrigin(t *testing.T) {
	origin, first, latest := testOutpoint(980, 0), testOutpoint(981, 0), testOutpoint(982, 0)
	untracked := testOutpoint(983, 0)
	g := newGraphContent()
	for _, outpoint := range []string{origin, first, latest, untracked} {
		g.set(outpoint, "<html></html>")
	}
	p, _, _ := newTestPolicy(t, "origin "+origin+" pin-outpoint "+first+"\norigin "+untracked+"\n", &fakeTXTLookup{})
	versions := &trackedVersions{versions: map[string][]string{origin: {origin, first, latest}}, content: map[string]string{}, pending: map[string]bool{}, immutable: map[string]bool{}}
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, Versions: versions, ContentScope: "site"})

	trackedEntry, _ := sitesfile.ParseEntry(origin)
	tracked, err := sh.ScopeReport(context.Background(), trackedEntry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tracked.Versions, []string{origin, first, latest}) || !tracked.Pinned || tracked.Latest != first {
		t.Fatalf("tracked report = %#v", tracked)
	}

	untrackedEntry, _ := sitesfile.ParseEntry(untracked)
	plain, err := sh.ScopeReport(context.Background(), untrackedEntry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain.Versions, []string{untracked}) {
		t.Fatalf("untracked versions = %#v", plain.Versions)
	}
}

func TestSiteScopeReportUsesEffectiveLimitSource(t *testing.T) {
	origin := testOutpoint(990, 0)
	g := newGraphContent()
	children := make([]string, 101)
	references := make([]string, 101)
	for i := range children {
		children[i] = testOutpoint(991+i, 0)
		references[i] = ref(children[i])
		g.set(children[i], "<html></html>")
	}
	g.set(origin, "<html>"+strings.Join(references, " ")+"</html>")
	p, _, _ := newTestPolicy(t, "origin "+origin+"\n", &fakeTXTLookup{})
	entry, _ := sitesfile.ParseEntry(origin)
	maxOutpoints := 100
	p.SetSiteLimits(map[string]SiteScopeLimits{siteLimitKey(entry): {MaxOutpoints: &maxOutpoints}})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, ContentScope: "site"})

	siteReport, err := sh.ScopeReport(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(siteReport.Scope.TruncatedBy, []string{"outpoints"}) || siteReport.Limits.Source != "site" || siteReport.Limits.MaxOutpoints != maxOutpoints {
		t.Fatalf("site report = %#v", siteReport)
	}

	p.SetSiteLimits(nil)
	nodeReport, err := sh.ScopeReport(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodeReport.Scope.TruncatedBy) != 0 || nodeReport.Limits.Source != "node" || nodeReport.Limits.MaxOutpoints != defaultScopeLimits.MaxOutpoints {
		t.Fatalf("node report = %#v", nodeReport)
	}
}

func TestSiteScopeReportCachesSortedOutpoints(t *testing.T) {
	origin := testOutpoint(1000, 0)
	g := newGraphContent()
	children := []string{testOutpoint(1001, 0), testOutpoint(1002, 0), testOutpoint(1003, 0), testOutpoint(1004, 0)}
	references := make([]string, len(children))
	for i, child := range children {
		references[i] = ref(child)
		g.set(child, "<html></html>")
	}
	g.set(origin, "<html>"+strings.Join(references, " ")+"</html>")
	p, _, _ := newTestPolicy(t, "origin "+origin+"\n", &fakeTXTLookup{})
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, ContentScope: "site"})
	entry, _ := sitesfile.ParseEntry(origin)
	result := sh.scope.scopeWithLimits(context.Background(), origin, origin, sh.limits)
	var sorts atomic.Int32
	result.sortOutpoints = func(outpoints []string) {
		sorts.Add(1)
		sort.Strings(outpoints)
	}
	var walked []string
	for after := 0; after < len(children)+1; after += 2 {
		report, err := sh.ScopeReport(context.Background(), entry, time.Second)
		if err != nil || !sort.StringsAreSorted(report.Scope.Outpoints) {
			t.Fatalf("report = %#v, %v", report, err)
		}
		end := after + 2
		if end > len(report.Scope.Outpoints) {
			end = len(report.Scope.Outpoints)
		}
		walked = append(walked, report.Scope.Outpoints[after:end]...)
	}
	want := append([]string{origin}, children...)
	sort.Strings(want)
	if !reflect.DeepEqual(walked, want) {
		t.Fatalf("paged outpoints = %#v, want %#v", walked, want)
	}

	var wait sync.WaitGroup
	for range 16 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			report, err := sh.ScopeReport(context.Background(), entry, time.Second)
			if err != nil || len(report.Scope.Outpoints) != len(children)+1 {
				t.Errorf("report = %#v, %v", report, err)
			}
		}()
	}
	wait.Wait()
	if got := sorts.Load(); got != 1 {
		t.Fatalf("outpoint sorts = %d, want one cached sort", got)
	}
}
