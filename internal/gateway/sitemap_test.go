package gateway

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

func siteMapJSON(entries ...string) []byte {
	return []byte("{" + strings.Join(entries, ",") + "}")
}

func siteMapPair(path, pointer string) string {
	return fmt.Sprintf("%q:%q", path, pointer)
}

func siteMapPointerFixture() []byte {
	return siteMapJSON(
		siteMapPair("index.html", "ord://"+strings.ToUpper(testTxid(1))+"_01"),
		siteMapPair("asset.css", testOutpoint(2, 7)),
	)
}

func TestParseSiteMapPointersAndContentType(t *testing.T) {
	second := testOutpoint(2, 7)
	parsed := parseSiteMap("ORD-FS/JSON; charset=utf-8", siteMapPointerFixture())
	if !parsed.Present || !parsed.Valid || parsed.Entries != 2 {
		t.Fatalf("unexpected parse result: %+v", parsed.SiteMapStatus)
	}
	if got := parsed.byPath["index.html"]; got != testOutpoint(1, 1) {
		t.Fatalf("pointer was not normalized: %q", got)
	}
	if got := parsed.byPath["asset.css"]; got != second {
		t.Fatalf("bare pointer changed: %q", got)
	}
	if got := parseSiteMap("application/json", siteMapJSON(siteMapPair("index.html", second))); got.Present {
		t.Fatalf("application/json must not be a map: %+v", got.SiteMapStatus)
	}
}

type siteMapBodyFixture struct {
	name string
	body []byte
}

func invalidSiteMapFixtures() []siteMapBodyFixture {
	op := testOutpoint(10, 0)
	return []siteMapBodyFixture{
		{"bare txid", siteMapJSON(siteMapPair("a", testTxid(10)))},
		{"inscription form", siteMapJSON(siteMapPair("a", testTxid(10)+"i0"))},
		{"duplicate", []byte(`{"a":"` + op + `","a":"` + op + `"}`)},
		{"non-string", []byte(`{"a":1}`)},
		{"non-object", []byte(`[]`)},
		{"trailing", []byte(`{} {}`)},
		{"bom", append([]byte{0xef, 0xbb, 0xbf}, []byte(`{}`)...)},
		{"leading slash", siteMapJSON(siteMapPair("/a", op))},
		{"dot", siteMapJSON(siteMapPair("a/./b", op))},
		{"dotdot", siteMapJSON(siteMapPair("a/../b", op))},
		{"empty segment", siteMapJSON(siteMapPair("a//b", op))},
		{"backslash", siteMapJSON(siteMapPair(`a\b`, op))},
		{"question", siteMapJSON(siteMapPair("a?b", op))},
		{"fragment", siteMapJSON(siteMapPair("a#b", op))},
		{"control", siteMapJSON(siteMapPair("a\x01b", op))},
		{"too long", siteMapJSON(siteMapPair(strings.Repeat("a", 513), op))},
		{"reserved", siteMapJSON(siteMapPair("content/a", op))},
	}
}

func TestParseSiteMapRejectsInvalidBodies(t *testing.T) {
	for _, tc := range invalidSiteMapFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			got := parseSiteMap(siteMapContentType, tc.body)
			if !got.Present || got.Valid || got.Error == "" {
				t.Fatalf("expected a fixed invalid verdict, got %+v", got.SiteMapStatus)
			}
		})
	}
}

func siteMapLimitFixtures() []struct {
	siteMapBodyFixture
	entries int
	reason  string
} {
	op := testOutpoint(20, 0)
	entries := make([]string, siteMapMaxEntries+1)
	for i := range entries {
		entries[i] = siteMapPair(fmt.Sprintf("p%d", i), op)
	}
	base := siteMapJSON(siteMapPair("a", op))
	atLimit := append(base, make([]byte, siteMapMaxBody-len(base))...)
	for i := len(base); i < len(atLimit); i++ {
		atLimit[i] = ' '
	}
	return []struct {
		siteMapBodyFixture
		entries int
		reason  string
	}{
		{siteMapBodyFixture{"512-byte path", siteMapJSON(siteMapPair(strings.Repeat("a", 512), op))}, 1, ""},
		{siteMapBodyFixture{"entry limit", siteMapJSON(entries[:siteMapMaxEntries]...)}, siteMapMaxEntries, ""},
		{siteMapBodyFixture{"entry limit plus one", siteMapJSON(entries...)}, 0, "entry limit"},
		{siteMapBodyFixture{"4 MiB", atLimit}, 1, ""},
		{siteMapBodyFixture{"4 MiB plus one", append(atLimit, ' ')}, 0, "body too large"},
	}
}

func TestParseSiteMapFormatLimits(t *testing.T) {
	for _, tc := range siteMapLimitFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			got := parseSiteMap(siteMapContentType, tc.body)
			if got.Valid != (tc.reason == "") || got.Entries != tc.entries || got.Error != tc.reason {
				t.Fatalf("unexpected limit verdict: %+v", got.SiteMapStatus)
			}
		})
	}
}

func siteMapExpanderFixture() []byte {
	a, b := testOutpoint(30, 0), testOutpoint(31, 0)
	return siteMapJSON(siteMapPair("a", a), siteMapPair("b", b), siteMapPair("c", "ord://"+a))
}

func TestSiteMapRootExpanderDeduplicatesInStableOrder(t *testing.T) {
	a, b := testOutpoint(30, 0), testOutpoint(31, 0)
	body := siteMapExpanderFixture()
	got := SiteMapRootExpander(siteMapContentType, body)
	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("unexpected expansion: %v", got)
	}
	if got := SiteMapRootExpander("application/json", body); got != nil {
		t.Fatalf("non-map expanded: %v", got)
	}
	if got := SiteMapRootExpander(siteMapContentType, []byte(`{"a":1}`)); got != nil {
		t.Fatalf("invalid map expanded: %v", got)
	}
}

func TestParseSiteMapView(t *testing.T) {
	type fixture struct {
		siteMapBodyFixture
		contentType string
	}
	cases := []fixture{
		{siteMapBodyFixture{"normalized pointers", siteMapPointerFixture()}, "ORD-FS/JSON; charset=utf-8"},
		{siteMapBodyFixture{"ordinary JSON", siteMapJSON(siteMapPair("index.html", testOutpoint(2, 7)))}, "application/json"},
		{siteMapBodyFixture{"several keys for one outpoint", siteMapExpanderFixture()}, siteMapContentType},
		{siteMapBodyFixture{"ordinary JSON with repeated outpoints", siteMapExpanderFixture()}, "application/json"},
	}
	for _, tc := range invalidSiteMapFixtures() {
		cases = append(cases, fixture{tc, siteMapContentType})
	}
	for _, tc := range siteMapLimitFixtures() {
		cases = append(cases, fixture{tc.siteMapBodyFixture, siteMapContentType})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := parseSiteMap(tc.contentType, tc.body)
			got := ParseSiteMap(tc.contentType, tc.body)
			if got.Present != want.Present || got.Valid != want.Valid || got.Reason != want.Error ||
				len(got.Entries) != want.Entries || !maps.Equal(got.ByPath, want.byPath) {
				t.Fatalf("view verdict or path lookup differs from parser: got %v/%v/%q (%d entries), want %+v",
					got.Present, got.Valid, got.Reason, len(got.Entries), want.SiteMapStatus)
			}
			if !slices.EqualFunc(got.Entries, want.ordered, func(view SiteMapEntry, entry siteMapEntry) bool {
				return view.Path == entry.path && view.Outpoint == entry.outpoint
			}) {
				t.Fatal("view entry order or values differ from parser")
			}
		})
	}
}
