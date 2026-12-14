package gateway

import (
	"fmt"
	"strings"
	"testing"
)

func siteMapJSON(entries ...string) []byte {
	return []byte("{" + strings.Join(entries, ",") + "}")
}

func siteMapPair(path, pointer string) string {
	return fmt.Sprintf("%q:%q", path, pointer)
}

func TestParseSiteMapPointersAndContentType(t *testing.T) {
	upper := strings.ToUpper(testTxid(1))
	second := testOutpoint(2, 7)
	parsed := parseSiteMap("ORD-FS/JSON; charset=utf-8", siteMapJSON(
		siteMapPair("index.html", "ord://"+upper+"_01"),
		siteMapPair("asset.css", second),
	))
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

func TestParseSiteMapRejectsInvalidBodies(t *testing.T) {
	op := testOutpoint(10, 0)
	cases := []struct {
		name string
		body []byte
	}{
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseSiteMap(siteMapContentType, tc.body)
			if !got.Present || got.Valid || got.Error == "" {
				t.Fatalf("expected a fixed invalid verdict, got %+v", got.SiteMapStatus)
			}
		})
	}
}

func TestParseSiteMapFormatLimits(t *testing.T) {
	op := testOutpoint(20, 0)
	acceptedPath := strings.Repeat("a", 512)
	if got := parseSiteMap(siteMapContentType, siteMapJSON(siteMapPair(acceptedPath, op))); !got.Valid {
		t.Fatalf("512-byte path rejected: %+v", got.SiteMapStatus)
	}

	entries := make([]string, siteMapMaxEntries+1)
	for i := range entries {
		entries[i] = siteMapPair(fmt.Sprintf("p%d", i), op)
	}
	if got := parseSiteMap(siteMapContentType, siteMapJSON(entries[:siteMapMaxEntries]...)); !got.Valid || got.Entries != siteMapMaxEntries {
		t.Fatalf("entry limit should be accepted: %+v", got.SiteMapStatus)
	}
	if got := parseSiteMap(siteMapContentType, siteMapJSON(entries...)); got.Valid || got.Error != "entry limit" {
		t.Fatalf("entry limit+1 should fail: %+v", got.SiteMapStatus)
	}

	base := siteMapJSON(siteMapPair("a", op))
	atLimit := append(base, make([]byte, siteMapMaxBody-len(base))...)
	for i := len(base); i < len(atLimit); i++ {
		atLimit[i] = ' '
	}
	if got := parseSiteMap(siteMapContentType, atLimit); !got.Valid {
		t.Fatalf("4 MiB body rejected: %+v", got.SiteMapStatus)
	}
	overLimit := append(atLimit, ' ')
	if got := parseSiteMap(siteMapContentType, overLimit); got.Valid || got.Error != "body too large" {
		t.Fatalf("4 MiB+1 body should fail: %+v", got.SiteMapStatus)
	}
}

func TestSiteMapRootExpanderDeduplicatesInStableOrder(t *testing.T) {
	a, b := testOutpoint(30, 0), testOutpoint(31, 0)
	body := siteMapJSON(siteMapPair("a", a), siteMapPair("b", b), siteMapPair("c", "ord://"+a))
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
