package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type siteMapFixture struct {
	origin, mapOut, index, about, css, notFound, exact, exactIndex string
	g                                                              *graphContent
	v                                                              *trackedVersions
}

func newSiteMapFixture() *siteMapFixture {
	f := &siteMapFixture{
		origin: testOutpoint(1200, 0), mapOut: testOutpoint(1201, 0),
		index: testOutpoint(1202, 0), about: testOutpoint(1203, 0),
		css: testOutpoint(1204, 0), notFound: testOutpoint(1205, 0),
		exact: testOutpoint(1206, 0), exactIndex: testOutpoint(1207, 0),
		g: newGraphContent(),
	}
	mapBody := siteMapJSON(
		siteMapPair("index.html", f.index),
		siteMapPair("about/index.html", f.about),
		siteMapPair("assets/site.css", f.css),
		siteMapPair("404.html", f.notFound),
		siteMapPair("exact", f.exact),
		siteMapPair("exact/index.html", f.exactIndex),
	)
	f.g.set(f.origin, "old root")
	f.g.set(f.mapOut, string(mapBody))
	f.g.setContentType(f.mapOut, siteMapContentType)
	f.g.set(f.index, "<h1>home</h1>")
	f.g.setContentType(f.index, "text/html")
	f.g.set(f.about, "<h1>about</h1>")
	f.g.setContentType(f.about, "text/html")
	f.g.set(f.css, "body{}")
	f.g.setContentType(f.css, "text/css")
	f.g.set(f.notFound, "custom missing")
	f.g.setContentType(f.notFound, "text/html")
	f.g.set(f.exact, "exact wins")
	f.g.setContentType(f.exact, "text/plain")
	f.g.set(f.exactIndex, "wrong index")
	f.v = &trackedVersions{versions: map[string][]string{f.origin: {f.origin, f.mapOut}}}
	return f
}

func (f *siteMapFixture) handler(t *testing.T, siteLine string) *SiteHandler {
	t.Helper()
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + f.origin}}
	p, _, _ := newTestPolicy(t, siteLine+"\n", lookup)
	return NewSiteHandler(SiteHandlerConfig{
		Policy: p, Content: f.g, Versions: f.v, ContentScope: "any", RootMaxAge: 30 * time.Second,
	})
}

func requestSite(sh *SiteHandler, target string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://site.example.org"+target, nil)
	req.Host = "site.example.org"
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	recorder := httptest.NewRecorder()
	sh.ServeHTTP(recorder, req)
	return recorder
}

func headerListHas(value, want string) bool {
	for _, item := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(item), want) {
			return true
		}
	}
	return false
}

func requireMapHeaders(t *testing.T, response *httptest.ResponseRecorder, f *siteMapFixture) {
	t.Helper()
	if got := response.Header().Get(siteMapHeader); got != f.mapOut {
		t.Fatalf("%s = %q, want %q", siteMapHeader, got, f.mapOut)
	}
	requireSiteMapCORS(t, response)
}

func requireSiteMapCORS(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	requireMapCORS(t, response, originHeader, outpointHeader, siteMapHeader)
}

func requireMapCORS(t *testing.T, response *httptest.ResponseRecorder, names ...string) {
	t.Helper()
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q", got)
	}
	expose := response.Header().Get("Access-Control-Expose-Headers")
	for _, name := range names {
		if !headerListHas(expose, name) {
			t.Errorf("exposed headers %q omit %s", expose, name)
		}
	}
}

func TestSiteRootRateLimitResponseHasCORS(t *testing.T) {
	f := newSiteMapFixture()
	f.v.versions[f.origin] = []string{f.origin}
	sh := f.handler(t, "domain site.example.org")
	sh.limiter = newLimiter(1, 1)
	now := time.Now()
	sh.limiter.now = func() time.Time { return now }
	headers := http.Header{"Origin": {"https://client.example"}}

	normal := requestSite(sh, "/", headers)
	expose := normal.Header().Get("Access-Control-Expose-Headers")
	if normal.Code != http.StatusOK || normal.Body.String() != "old root" ||
		normal.Header().Get("Access-Control-Allow-Origin") != "*" ||
		expose != originHeader+", "+outpointHeader {
		t.Fatalf("normal root response = %d, headers %v, body %q", normal.Code, normal.Header(), normal.Body)
	}
	limited := requestSite(sh, "/", headers)
	if limited.Code != http.StatusTooManyRequests || limited.Body.Len() != 0 {
		t.Fatalf("limited root response = %d, body %q", limited.Code, limited.Body)
	}
	header := limited.Header()
	if header.Get("Retry-After") != "1" || header.Get("Access-Control-Allow-Origin") != "*" ||
		header.Get("Access-Control-Expose-Headers") != expose+", Retry-After" {
		t.Fatalf("limited root response headers = %v", header)
	}
}

func TestSiteMapRoutesAndHeaders(t *testing.T) {
	f := newSiteMapFixture()
	sh := f.handler(t, "domain site.example.org")

	root := requestSite(sh, "/", nil)
	if root.Code != http.StatusOK || root.Body.String() != "<h1>home</h1>" {
		t.Fatalf("root = %d %q", root.Code, root.Body.String())
	}
	requireMapHeaders(t, root, f)
	if root.Header().Get(originHeader) != f.origin || root.Header().Get(outpointHeader) != f.index {
		t.Fatalf("root mirror headers = %q %q", root.Header().Get(originHeader), root.Header().Get(outpointHeader))
	}
	if root.Header().Get("Content-Type") != "text/html" || root.Header().Get("Cache-Control") != "public, max-age=30" {
		t.Fatalf("root content headers = %#v", root.Header())
	}
	if root.Header().Get("ETag") != `"`+f.index+`"` {
		t.Fatalf("root ETag = %q", root.Header().Get("ETag"))
	}
	mappedLatest := requestSite(sh, "/", http.Header{"If-None-Match": {`"` + f.mapOut + `"`}})
	if mappedLatest.Code != http.StatusOK || mappedLatest.Body.String() != "<h1>home</h1>" || mappedLatest.Header().Get("ETag") != `"`+f.index+`"` {
		t.Fatalf("map latest conditional root = %d %q headers %#v", mappedLatest.Code, mappedLatest.Body.String(), mappedLatest.Header())
	}
	requireMapHeaders(t, mappedLatest, f)

	redirect := requestSite(sh, "/about?from=nav", nil)
	if redirect.Code != http.StatusMovedPermanently || redirect.Header().Get("Location") != "/about/?from=nav" {
		t.Fatalf("redirect = %d Location %q", redirect.Code, redirect.Header().Get("Location"))
	}
	requireMapHeaders(t, redirect, f)
	about := requestSite(sh, "/about/", nil)
	if about.Code != http.StatusOK || about.Body.String() != "<h1>about</h1>" || about.Header().Get(outpointHeader) != f.about {
		t.Fatalf("about = %d %q outpoint %q", about.Code, about.Body.String(), about.Header().Get(outpointHeader))
	}
	exact := requestSite(sh, "/exact", nil)
	if exact.Code != http.StatusOK || exact.Body.String() != "exact wins" || exact.Header().Get(outpointHeader) != f.exact {
		t.Fatalf("exact = %d %q outpoint %q", exact.Code, exact.Body.String(), exact.Header().Get(outpointHeader))
	}

	missing := requestSite(sh, "/missing", nil)
	if missing.Code != http.StatusNotFound || missing.Body.String() != "custom missing" {
		t.Fatalf("missing = %d %q outpoint %q", missing.Code, missing.Body.String(), missing.Header().Get(outpointHeader))
	}
	requireNoMapIDs(t, missing)
	requireSiteMapCORS(t, missing)
	seq := requestSite(sh, "/?seq=0", nil)
	if seq.Code != http.StatusNotFound {
		t.Fatalf("root seq = %d %q", seq.Code, seq.Body.String())
	}
	requireNoMapIDs(t, seq)
	requireSiteMapCORS(t, seq)

	notModified := requestSite(sh, "/", http.Header{"If-None-Match": {`"` + f.index + `"`}})
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
		t.Fatalf("conditional root = %d %q", notModified.Code, notModified.Body.String())
	}
	requireMapHeaders(t, notModified, f)
	if notModified.Header().Get(originHeader) != f.origin || notModified.Header().Get(outpointHeader) != f.index {
		t.Fatalf("304 mirror headers = %#v", notModified.Header())
	}
	if notModified.Header().Get("ETag") != `"`+f.index+`"` {
		t.Fatalf("304 ETag = %q", notModified.Header().Get("ETag"))
	}

	nestedBody := string(siteMapJSON(siteMapPair("index.html", f.index)))
	f.g.set(f.css, nestedBody)
	f.g.setContentType(f.css, siteMapContentType)
	nested := requestSite(sh, "/assets/site.css", nil)
	if nested.Code != http.StatusOK || nested.Body.String() != nestedBody || nested.Header().Get("Content-Type") != siteMapContentType {
		t.Fatalf("mapped map target = %d %q type %q", nested.Code, nested.Body.String(), nested.Header().Get("Content-Type"))
	}
}

func TestSiteMapPlain404AndRedirectSafety(t *testing.T) {
	f := newSiteMapFixture()
	f.g.set(f.mapOut, string(siteMapJSON(siteMapPair("index.html", f.index), siteMapPair("safe/index.html", f.about))))
	sh := f.handler(t, "domain site.example.org")
	missing := requestSite(sh, "/missing", nil)
	if missing.Code != http.StatusNotFound || missing.Body.String() != "404 page not found\n" {
		t.Fatalf("plain missing = %d %q", missing.Code, missing.Body.String())
	}
	requireNoMapIDs(t, missing)
	requireSiteMapCORS(t, missing)
	for _, path := range []string{"//evil.example", "/%2F%2Fevil.example"} {
		response := requestSite(sh, path, nil)
		if response.Code >= 300 && response.Code < 400 {
			t.Fatalf("%s redirected to %q", path, response.Header().Get("Location"))
		}
		if location := response.Header().Get("Location"); strings.HasPrefix(location, "//") {
			t.Fatalf("%s emitted off-host Location %q", path, location)
		}
		requireNoMapIDs(t, response)
		requireSiteMapCORS(t, response)
	}
}

func TestInvalidSiteMapFailsEveryPath(t *testing.T) {
	f := newSiteMapFixture()
	f.g.set(f.mapOut, `{"index.html":1}`)
	sh := f.handler(t, "domain site.example.org")
	for _, path := range []string{"/", "/about", "/missing"} {
		response := requestSite(sh, path, nil)
		if response.Code != http.StatusBadGateway || response.Body.String() != "invalid site map\n" {
			t.Fatalf("%s = %d %q", path, response.Code, response.Body.String())
		}
		requireNoMapIDs(t, response)
		requireSiteMapCORS(t, response)
	}
}

func TestPinnedAndOriginSiteMaps(t *testing.T) {
	f := newSiteMapFixture()
	newer := testOutpoint(1210, 0)
	newerIndex := testOutpoint(1211, 0)
	f.g.set(newer, string(siteMapJSON(siteMapPair("index.html", newerIndex))))
	f.g.setContentType(newer, siteMapContentType)
	f.g.set(newerIndex, "newer")
	f.v.versions[f.origin] = []string{f.origin, f.mapOut, newer}
	sh := f.handler(t, "domain site.example.org pin-seq 1")
	if got := requestSite(sh, "/", nil); got.Code != http.StatusOK || got.Body.String() != "<h1>home</h1>" || got.Header().Get(siteMapHeader) != f.mapOut {
		t.Fatalf("pinned map = %d %q map %q", got.Code, got.Body.String(), got.Header().Get(siteMapHeader))
	}

	origin := testOutpoint(1220, 0)
	g := newGraphContent()
	g.set(origin, string(siteMapJSON(siteMapPair("index.html", f.index))))
	g.setContentType(origin, siteMapContentType)
	g.set(f.index, "origin map")
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)
	originHandler := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, ContentScope: "any"})
	if got := requestSite(originHandler, "/", nil); got.Code != http.StatusOK || got.Body.String() != "origin map" || got.Header().Get(siteMapHeader) != origin {
		t.Fatalf("origin map = %d %q map %q", got.Code, got.Body.String(), got.Header().Get(siteMapHeader))
	}
}

func TestNonMapSiteCompatibilityAndCORS(t *testing.T) {
	origin := testOutpoint(1230, 0)
	g := newGraphContent()
	g.set(origin, "plain root")
	g.setContentType(origin, "text/plain")
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)
	sh := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, ContentScope: "any", RootMaxAge: 60 * time.Second})
	root := requestSite(sh, "/", nil)
	if root.Code != http.StatusOK || root.Body.String() != "plain root" || root.Header().Get("ETag") != `"`+origin+`"` || root.Header().Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("non-map root = %d %q headers %#v", root.Code, root.Body.String(), root.Header())
	}
	if root.Header().Get(siteMapHeader) != "" || root.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("non-map map/CORS headers = %#v", root.Header())
	}
	if expose := root.Header().Get("Access-Control-Expose-Headers"); !headerListHas(expose, originHeader) || !headerListHas(expose, outpointHeader) {
		t.Fatalf("non-map exposed headers = %q", expose)
	}
	unknown := requestSite(sh, "/unknown", nil)
	if unknown.Code != http.StatusNotFound || unknown.Header().Get(siteMapHeader) != "" {
		t.Fatalf("non-map unknown = %d headers %#v", unknown.Code, unknown.Header())
	}
}

func TestNonMapRootConditionalFetchFailure(t *testing.T) {
	origin := testOutpoint(1240, 0)
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)

	matching := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: newGraphContent(), ContentScope: "any"})
	headers := make(http.Header)
	headers.Set("If-None-Match", `"`+origin+`"`)
	response := requestSite(matching, "/", headers)
	if response.Code != http.StatusNotModified || response.Header().Get("ETag") != `"`+origin+`"` {
		t.Fatalf("conditional failed root = %d headers %#v", response.Code, response.Header())
	}

	unconditional := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: newGraphContent(), ContentScope: "any"})
	response = requestSite(unconditional, "/", nil)
	if response.Code != http.StatusBadGateway || response.Body.String() != "fetch failed\n" {
		t.Fatalf("unconditional failed root = %d %q", response.Code, response.Body.String())
	}
}

func TestCancelledSiteMapWaiterDoesNotLogFetchFailure(t *testing.T) {
	origin := testOutpoint(1250, 0)
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)
	fetcher := &blockingMapFetcher{
		started: make(chan struct{}), release: make(chan struct{}),
		body: siteMapJSON(siteMapPair("index.html", testOutpoint(1251, 0))),
	}
	defer func() {
		select {
		case <-fetcher.release:
		default:
			close(fetcher.release)
		}
	}()
	handler, logs := newCapturingHandler()
	sh := NewSiteHandler(SiteHandlerConfig{
		Policy: p, Content: fetcher, ContentScope: "any", Logger: slog.New(handler),
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "http://site.example.org/", nil).WithContext(ctx)
	req.Host = "site.example.org"
	done := make(chan struct{})
	go func() {
		sh.ServeHTTP(httptest.NewRecorder(), req)
		close(done)
	}()
	<-fetcher.started
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled handler did not stop waiting")
	}
	close(fetcher.release)
	if result := sh.siteMaps.load(context.Background(), origin); !result.Valid {
		t.Fatalf("detached fetch did not populate the map cache: %+v", result.SiteMapStatus)
	}
	if got := strings.Count(logs.String(), "gateway site map fetch failed"); got != 0 {
		t.Fatalf("cancelled waiter logged %d fetch failures: %s", got, logs.String())
	}

	failing := NewSiteHandler(SiteHandlerConfig{
		Policy: p, Content: &fakeContent{err: context.Canceled}, ContentScope: "any", Logger: slog.New(handler),
	})
	if response := requestSite(failing, "/", nil); response.Code != http.StatusBadGateway {
		t.Fatalf("real fetch failure = %d %q", response.Code, response.Body.String())
	}
	if got := strings.Count(logs.String(), "gateway site map fetch failed"); got != 1 {
		t.Fatalf("real fetch failure logged %d times, want 1: %s", got, logs.String())
	}
}

func requireNoMapIDs(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	for _, name := range []string{originHeader, outpointHeader, siteMapHeader, "X-Ord-Seq", "ETag"} {
		if value := response.Header().Get(name); value != "" {
			t.Errorf("status %d carries %s: %q", response.Code, name, value)
		}
	}
}
