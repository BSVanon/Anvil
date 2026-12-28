package gateway

import (
	"net/http"
	"strings"
	"testing"
)

func newQueryPinNonMapSite(t *testing.T, body string) *SiteHandler {
	t.Helper()
	return buildTestSiteHandler(t, "site.example.org", testOutpoint(1208, 0),
		&fakeContent{data: []byte(body), ct: "text/html"}, "any")
}

func TestSiteQueryPinRoot(t *testing.T) {
	f := newSiteMapFixture()
	for _, site := range []struct {
		name     string
		handler  *SiteHandler
		rootBody string
	}{
		{"map", f.handler(t, "domain site.example.org"), "<h1>home</h1>"},
		{"non-map", newQueryPinNonMapSite(t, "<h1>plain home</h1>"), "<h1>plain home</h1>"},
	} {
		t.Run(site.name, func(t *testing.T) {
			root := requestSite(site.handler, "/", nil)
			etag := root.Result().Header.Get("ETag")
			if root.Code != http.StatusOK || root.Body.String() != site.rootBody || etag == "" {
				t.Fatalf("plain root: got status %d, body %q, ETag %q", root.Code, root.Body, etag)
			}

			for _, query := range []string{
				"seq=", "seq", "seq=-1", "seq=abc", "a=1&seq=2", "seq=1&seq=2", "seq=%31", "%73eq=1",
			} {
				t.Run("reject/"+query, func(t *testing.T) {
					got := requestSite(site.handler, "/?"+query, http.Header{"Origin": {"https://client.example"}})
					if got.Code != http.StatusNotFound || strings.Contains(got.Body.String(), site.rootBody) {
						t.Fatalf("root with seq: got status %d and body %q, want 404 without the root body", got.Code, got.Body)
					}
					if site.name == "map" {
						requireMapHeaders(t, got, f)
					}
				})
			}

			for _, query := range []string{"SEQ=1", "other=1", "seq%3D1", "a=1;seq=2"} {
				t.Run("serve/"+query, func(t *testing.T) {
					got := requestSite(site.handler, "/?"+query, nil)
					gotETag := got.Result().Header.Get("ETag")
					if got.Code != http.StatusOK || got.Body.String() != site.rootBody || gotETag != etag {
						t.Fatalf("got status %d, body %q, ETag %q, want 200, %q, %q",
							got.Code, got.Body, gotETag, site.rootBody, etag)
					}
				})
			}
		})
	}
}

func TestSiteQueryPinMappedFiles(t *testing.T) {
	f := newSiteMapFixture()
	sh := f.handler(t, "domain site.example.org")
	for _, tc := range []struct {
		path, query, outpoint, body string
	}{
		{"/exact", "seq=3", f.exact, "exact wins"},
		{"/assets/site.css", "v=9", f.css, "body{}"},
		{"/exact", "seq=1&seq=2", f.exact, "exact wins"},
	} {
		target := tc.path + "?" + tc.query
		t.Run(target, func(t *testing.T) {
			plain := requestSite(sh, tc.path, nil)
			if plain.Code != http.StatusOK || plain.Body.String() != tc.body || plain.Result().Header.Get(outpointHeader) != tc.outpoint {
				t.Fatalf("plain path: got status %d, body %q, outpoint %q", plain.Code, plain.Body, plain.Result().Header.Get(outpointHeader))
			}
			got := requestSite(sh, target, nil)
			outpoint := got.Result().Header.Get(outpointHeader)
			if got.Code != http.StatusOK || got.Body.String() != plain.Body.String() || outpoint != tc.outpoint {
				t.Fatalf("got status %d, body %q, outpoint %q, want 200, %q, %q", got.Code, got.Body, outpoint, tc.body, tc.outpoint)
			}
		})
	}
}

func TestSiteQueryPinRedirect(t *testing.T) {
	f := newSiteMapFixture()
	sh := f.handler(t, "domain site.example.org")
	for _, suffix := range []string{"?", "?x=1&x=2", "?q=%2F%3F", "?a=%20b"} {
		t.Run(suffix, func(t *testing.T) {
			got := requestSite(sh, "/about"+suffix, http.Header{"Origin": {"https://client.example"}})
			want := "/about/" + suffix
			if location := got.Result().Header.Get("Location"); got.Code != http.StatusMovedPermanently || location != want {
				t.Fatalf("got status %d, Location %q, want 301 and %q", got.Code, location, want)
			}
			requireMapHeaders(t, got, f)
		})
	}
}

func TestSiteQueryPinMissing(t *testing.T) {
	f := newSiteMapFixture()
	sh := f.handler(t, "domain site.example.org")
	got := requestSite(sh, "/missing?seq=1", nil)
	outpoint := got.Result().Header.Get(outpointHeader)
	if got.Code != http.StatusNotFound || got.Body.String() != "custom missing" || outpoint != f.notFound {
		t.Fatalf("got status %d, body %q, outpoint %q, want 404 from 404.html (%s)", got.Code, got.Body, outpoint, f.notFound)
	}
}

func TestSiteQueryPinCanonicalization(t *testing.T) {
	f := newSiteMapFixture()
	f.g.set(f.mapOut, string(siteMapJSON(
		siteMapPair("index.html", f.index),
		siteMapPair("404.html", f.notFound),
		siteMapPair("a", f.exact),
		siteMapPair("a/b", f.css),
		siteMapPair("x", f.about),
		siteMapPair("exact", f.exact),
		siteMapPair("exact/index.html", f.exactIndex),
	)))
	sh := f.handler(t, "domain site.example.org")
	for _, tc := range []struct {
		path           string
		status         int
		outpoint, body string
	}{
		{"/a", http.StatusOK, f.exact, "exact wins"},
		{"/a%3Fb", http.StatusNotFound, f.notFound, "custom missing"},
		{"/a%2Fb", http.StatusOK, f.css, "body{}"},
		{"/a/../index.html", http.StatusNotFound, f.notFound, "custom missing"},
		{"//index.html", http.StatusNotFound, f.notFound, "custom missing"},
		{"/./index.html", http.StatusNotFound, f.notFound, "custom missing"},
		{"/x", http.StatusOK, f.about, "<h1>about</h1>"},
		{"/%2e%2e/x", http.StatusNotFound, f.notFound, "custom missing"},
		{"/index.html/", http.StatusNotFound, f.notFound, "custom missing"},
		{"/INDEX.HTML", http.StatusNotFound, f.notFound, "custom missing"},
		{"/exact/", http.StatusOK, f.exactIndex, "wrong index"},
		{"/a/", http.StatusNotFound, f.notFound, "custom missing"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got := requestSite(sh, tc.path, nil)
			outpoint := got.Result().Header.Get(outpointHeader)
			if got.Code != tc.status || got.Body.String() != tc.body || outpoint != tc.outpoint {
				t.Fatalf("got status %d, body %q, outpoint %q, want %d, %q, %q",
					got.Code, got.Body, outpoint, tc.status, tc.body, tc.outpoint)
			}
		})
	}
}

func TestSiteQueryPinMapHeader(t *testing.T) {
	f := newSiteMapFixture()
	mapped := f.handler(t, "domain site.example.org")
	plain := newQueryPinNonMapSite(t, "<h1>plain home</h1>")
	for _, tc := range []struct {
		name, path string
		handler    *SiteHandler
		status     int
		wantMap    string
	}{
		{"map exact", "/exact", mapped, http.StatusOK, f.mapOut},
		{"map folder", "/about", mapped, http.StatusMovedPermanently, f.mapOut},
		{"map custom 404", "/missing", mapped, http.StatusNotFound, f.mapOut},
		{"non-map root", "/", plain, http.StatusOK, ""},
		{"non-map missing", "/missing", plain, http.StatusNotFound, ""},
		{"non-map seq", "/?seq=1", plain, http.StatusNotFound, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := requestSite(tc.handler, tc.path, nil)
			headers := got.Result().Header.Values(siteMapHeader)
			if got.Code != tc.status {
				t.Fatalf("got status %d, want %d", got.Code, tc.status)
			}
			if tc.wantMap == "" {
				if len(headers) != 0 {
					t.Fatalf("got %s %q, want header absent", siteMapHeader, headers)
				}
			} else if len(headers) != 1 || headers[0] != tc.wantMap {
				t.Fatalf("got %s %q, want one value %q", siteMapHeader, headers, tc.wantMap)
			}
		})
	}
}
