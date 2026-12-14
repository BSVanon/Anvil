package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

func TestSiteScopeReportSiteMapBlock(t *testing.T) {
	f := newSiteMapFixture()
	sh := f.handler(t, "origin "+f.origin)
	entry, err := sitesfile.ParseEntry(f.origin)
	if err != nil {
		t.Fatal(err)
	}

	report, err := sh.ScopeReport(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := ScopeReportSiteMap{Present: true, Valid: true, Entries: 6}
	if report.Latest != f.mapOut || report.SiteMap != want {
		t.Fatalf("latest = %s, site map = %#v, want %#v", report.Latest, report.SiteMap, want)
	}
}

func TestSiteScopeReportSiteMapBlockForInvalidAndPlainSites(t *testing.T) {
	f := newSiteMapFixture()
	f.g.set(f.mapOut, `{"index.html": 5}`)
	sh := f.handler(t, "origin "+f.origin)
	entry, err := sitesfile.ParseEntry(f.origin)
	if err != nil {
		t.Fatal(err)
	}
	report, err := sh.ScopeReport(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !report.SiteMap.Present || report.SiteMap.Valid || report.SiteMap.Entries != 0 || report.SiteMap.Error == "" {
		t.Fatalf("invalid map block = %#v", report.SiteMap)
	}

	plain := newSiteMapFixture()
	plain.g.setContentType(plain.mapOut, "text/html")
	plain.g.set(plain.mapOut, "<html>plain</html>")
	sh = plain.handler(t, "origin "+plain.origin)
	report, err = sh.ScopeReport(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if report.SiteMap != (ScopeReportSiteMap{}) {
		t.Fatalf("plain site map block = %#v", report.SiteMap)
	}
}

func TestSiteScopeReportSiteMapBlockWhenLatestCannotBeFetched(t *testing.T) {
	f := newSiteMapFixture()
	delete(f.g.nodes, f.mapOut)
	sh := f.handler(t, "origin "+f.origin)
	entry, err := sitesfile.ParseEntry(f.origin)
	if err != nil {
		t.Fatal(err)
	}
	report, err := sh.ScopeReport(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if report.SiteMap != (ScopeReportSiteMap{Error: "fetch failed"}) {
		t.Fatalf("unfetchable latest site map block = %#v", report.SiteMap)
	}
}
