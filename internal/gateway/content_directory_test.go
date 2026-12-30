package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
)

type directoryGraph struct {
	*graphContent
	resolved map[string]content.DirectoryPointer
	refused  map[string]string
}

func (g *directoryGraph) ResolveDirectoryPointer(w http.ResponseWriter, _ *http.Request, raw string) (content.DirectoryPointer, bool) {
	if pointer, ok := g.resolved[raw]; ok {
		return pointer, true
	}
	if outpoint, ok := parseOutpoint(raw); ok {
		outpoint, ok = g.GateOutpoint(w, outpoint)
		if !ok {
			return content.DirectoryPointer{}, false
		}
		return content.DirectoryPointer{Outpoint: outpoint, CacheControl: content.ImmutableCacheControl}, true
	}
	http.Error(w, "invalid txid", http.StatusBadRequest)
	return content.DirectoryPointer{}, false
}

func (g *directoryGraph) GateOutpoint(w http.ResponseWriter, raw string) (string, bool) {
	outpoint, ok := parseOutpoint(raw)
	if !ok {
		http.Error(w, "invalid txid", http.StatusBadRequest)
		return "", false
	}
	if body, refused := g.refused[outpoint]; refused {
		http.Error(w, body, http.StatusNotFound)
		return "", false
	}
	return outpoint, true
}

type directoryFixture struct {
	mapOut, nonMap, index, about, missing, exact string
	graph                                        *directoryGraph
	handler                                      *ContentDirectory
}

func newDirectoryFixture() *directoryFixture {
	f := &directoryFixture{
		mapOut: testOutpoint(3000, 0), nonMap: testOutpoint(3001, 0),
		index: testOutpoint(3002, 0), about: testOutpoint(3003, 0),
		missing: testOutpoint(3004, 0), exact: testOutpoint(3005, 0),
	}
	g := &directoryGraph{graphContent: newGraphContent(), resolved: map[string]content.DirectoryPointer{}, refused: map[string]string{}}
	g.set(f.mapOut, string(siteMapJSON(
		siteMapPair("index.html", f.index),
		siteMapPair("about/index.html", f.about),
		siteMapPair("404.html", f.missing),
		siteMapPair("exact", f.exact),
	)))
	g.setContentType(f.mapOut, siteMapContentType)
	g.set(f.nonMap, "ordinary")
	g.setContentType(f.nonMap, "text/plain")
	g.set(f.index, "home")
	g.setContentType(f.index, "text/html")
	g.set(f.about, `<a href="../index.html">home</a>`)
	g.setContentType(f.about, "text/html")
	g.set(f.missing, "custom missing")
	g.setContentType(f.missing, "text/html")
	g.set(f.exact, "exact")
	g.setContentType(f.exact, "text/plain")
	f.graph, f.handler = g, newContentDirectory(g)
	return f
}

func requestDirectory(handler http.Handler, target string, headers http.Header) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.Handle("GET /content/{origin}/{path...}", handler)
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, req)
	return recorder
}

func TestContentDirectoryRouteTable(t *testing.T) {
	f := newDirectoryFixture()
	base := "/content/" + f.mapOut

	t.Run("trailing slash serves index", func(t *testing.T) {
		got := requestDirectory(f.handler, base+"/", nil)
		if got.Code != http.StatusOK || got.Body.String() != "home" {
			t.Fatalf("response = %d %q", got.Code, got.Body.String())
		}
	})
	t.Run("exact path", func(t *testing.T) {
		got := requestDirectory(f.handler, base+"/exact", nil)
		if got.Code != http.StatusOK || got.Body.String() != "exact" {
			t.Fatalf("response = %d %q", got.Code, got.Body.String())
		}
	})
	t.Run("directory redirect", func(t *testing.T) {
		got := requestDirectory(f.handler, base+"/about?x=1", nil)
		if got.Code != http.StatusMovedPermanently || got.Header().Get("Location") != base+"/about/?x=1" {
			t.Fatalf("response = %d to %q", got.Code, got.Header().Get("Location"))
		}
	})
	t.Run("directory index", func(t *testing.T) {
		got := requestDirectory(f.handler, base+"/about/", nil)
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "../index.html") {
			t.Fatalf("response = %d %q", got.Code, got.Body.String())
		}
	})
	t.Run("missing uses custom 404", func(t *testing.T) {
		got := requestDirectory(f.handler, base+"/absent", nil)
		if got.Code != http.StatusNotFound || got.Body.String() != "custom missing" {
			t.Fatalf("response = %d %q", got.Code, got.Body.String())
		}
		requireNoMapIDs(t, got)
	})
	t.Run("non map", func(t *testing.T) {
		got := requestDirectory(f.handler, "/content/"+f.nonMap+"/path", nil)
		if got.Code != http.StatusNotFound {
			t.Fatalf("response = %d %q", got.Code, got.Body.String())
		}
	})
	t.Run("invalid map", func(t *testing.T) {
		invalid := testOutpoint(3006, 0)
		f.graph.set(invalid, `{"index.html":1}`)
		f.graph.setContentType(invalid, siteMapContentType)
		got := requestDirectory(f.handler, "/content/"+invalid+"/path", nil)
		if got.Code != http.StatusBadGateway || got.Body.String() != "invalid site map\n" || got.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("response = %d %q", got.Code, got.Body.String())
		}
		requireNoMapIDs(t, got)
	})
	t.Run("map fetch failure", func(t *testing.T) {
		missing := testOutpoint(3007, 0)
		got := requestDirectory(f.handler, "/content/"+missing+"/path", nil)
		if got.Code != http.StatusBadGateway || got.Body.String() != "fetch failed\n" || got.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("response = %d %v %q", got.Code, got.Header(), got.Body.String())
		}
	})
	t.Run("entry fetch failure", func(t *testing.T) {
		mapOutpoint, missingEntry := testOutpoint(3008, 0), testOutpoint(3009, 0)
		f.graph.set(mapOutpoint, string(siteMapJSON(siteMapPair("index.html", missingEntry))))
		f.graph.setContentType(mapOutpoint, siteMapContentType)
		got := requestDirectory(f.handler, "/content/"+mapOutpoint+"/", nil)
		if got.Code != http.StatusBadGateway || got.Body.String() != "fetch failed\n" || got.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("response = %d %v %q", got.Code, got.Header(), got.Body.String())
		}
		requireNoMapIDs(t, got)
	})
}

func TestVersionedDirectoryErrorCORS(t *testing.T) {
	f := newDirectoryFixture()
	origin := testOutpoint(3010, 0)
	locator := origin + ":1"
	f.graph.resolved[locator] = content.DirectoryPointer{
		Outpoint: f.mapOut, CacheControl: content.ImmutableCacheControl,
		Versioned: true, Origin: origin, OrdSeq: 1,
	}
	base := "/content/" + locator
	names := []string{outpointHeader, siteMapHeader, content.OriginHeader, content.OrdSeqHeader}
	success := requestDirectory(f.handler, base+"/exact", nil)
	if success.Code != http.StatusOK || success.Header().Get(content.OriginHeader) != origin ||
		success.Header().Get(content.OrdSeqHeader) != "1" {
		t.Fatalf("versioned success = %d %v", success.Code, success.Header())
	}
	requireMapCORS(t, success, names...)

	missing := requestDirectory(f.handler, base+"/absent", nil)
	if missing.Code != http.StatusNotFound || missing.Body.String() != "custom missing" {
		t.Fatalf("versioned error = %d %q", missing.Code, missing.Body.String())
	}
	requireNoMapIDs(t, missing)
	requireMapCORS(t, missing, names...)
}

func TestContentDirectoryHeadersConditionalCacheAndGate(t *testing.T) {
	f := newDirectoryFixture()
	base := "/content/" + f.mapOut
	got := requestDirectory(f.handler, base+"/exact", nil)
	if got.Header().Get("Content-Type") != "text/plain" || got.Header().Get("ETag") != `"`+f.exact+`"` ||
		got.Header().Get(outpointHeader) != f.exact || got.Header().Get(siteMapHeader) != f.mapOut ||
		got.Header().Get("Cache-Control") != content.ImmutableCacheControl {
		t.Fatalf("entry headers = %v", got.Header())
	}
	for _, name := range []string{outpointHeader, siteMapHeader} {
		if !headerListHas(got.Header().Get("Access-Control-Expose-Headers"), name) {
			t.Fatalf("exposed headers omit %s: %q", name, got.Header().Get("Access-Control-Expose-Headers"))
		}
	}
	notModified := requestDirectory(f.handler, base+"/exact", http.Header{"If-None-Match": {`"` + f.exact + `"`}})
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
		t.Fatalf("conditional = %d %q", notModified.Code, notModified.Body.String())
	}

	versioned := f.mapOut + ":1"
	f.graph.resolved[versioned] = content.DirectoryPointer{Outpoint: f.mapOut, CacheControl: "public, max-age=17"}
	short := requestDirectory(f.handler, "/content/"+versioned+"/exact", nil)
	if short.Code != http.StatusOK || short.Header().Get("Cache-Control") != "public, max-age=17" {
		t.Fatalf("versioned cache = %d %v", short.Code, short.Header())
	}

	t.Run("scoped refuses out-of-scope entry", func(t *testing.T) {
		f.graph.refused[f.exact] = "content not found"
		refused := requestDirectory(f.handler, base+"/exact", nil)
		if refused.Code != http.StatusNotFound || refused.Body.String() != "content not found\n" || refused.Header().Get(siteMapHeader) != "" {
			t.Fatalf("refused entry = %d %v %q", refused.Code, refused.Header(), refused.Body.String())
		}
	})
	t.Run("off refuses map", func(t *testing.T) {
		f.graph.refused[f.mapOut] = "content not found"
		refusedMap := requestDirectory(f.handler, base+"/", nil)
		if refusedMap.Code != http.StatusNotFound || refusedMap.Header().Get(siteMapHeader) != "" {
			t.Fatalf("refused map = %d %v %q", refusedMap.Code, refusedMap.Header(), refusedMap.Body.String())
		}
	})
}

func TestContentDirectoryRelativeLinkResolves(t *testing.T) {
	f := newDirectoryFixture()
	pagePath := "/content/" + f.mapOut + "/about/index.html"
	page := requestDirectory(f.handler, pagePath, nil)
	base, _ := url.Parse("https://node.example" + pagePath)
	relative, _ := url.Parse("../index.html")
	resolved := base.ResolveReference(relative)
	got := requestDirectory(f.handler, resolved.RequestURI(), nil)
	if page.Code != http.StatusOK || got.Code != http.StatusOK || got.Body.String() != "home" {
		t.Fatalf("page %d resolved %s to %d %q", page.Code, resolved.Path, got.Code, got.Body.String())
	}
}

func TestORDFSFixtureDecodedPathsOnSiteAndContentRoutes(t *testing.T) {
	origin := "ef43e9b81fec5f93a7dbcdade000466a6232f692c8633aa0e8454689f3c614b2_0"
	latest := "015dcd69d0d6bda5a6c3013fe5749acc27adb34de07eb9dee6253fde2c74d842_0"
	originBody, err := os.ReadFile("testdata/ordfs/" + origin + ".json")
	if err != nil {
		t.Fatal(err)
	}
	latestBody, err := os.ReadFile("testdata/ordfs/" + latest + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var latestMap map[string]string
	if err := json.Unmarshal(latestBody, &latestMap); err != nil {
		t.Fatal(err)
	}
	decodedOutpoint, literalOutpoint := testOutpoint(9100, 0), testOutpoint(9101, 0)
	latestMap["über uns/index.html"] = decodedOutpoint
	latestMap["%C3%BCber%20uns/index.html"] = literalOutpoint
	latestBody, err = json.Marshal(latestMap)
	if err != nil {
		t.Fatal(err)
	}

	g := &directoryGraph{graphContent: newGraphContent(), resolved: map[string]content.DirectoryPointer{}, refused: map[string]string{}}
	for outpoint, body := range map[string][]byte{origin: originBody, latest: latestBody} {
		g.set(outpoint, string(body))
		g.setContentType(outpoint, siteMapContentType)
	}
	parsed := parseSiteMap(siteMapContentType, latestBody)
	for _, entry := range parsed.ordered {
		g.set(entry.outpoint, "fixture entry")
		g.setContentType(entry.outpoint, "text/html")
	}
	g.set(decodedOutpoint, "decoded entry")
	g.set(literalOutpoint, "literal percent entry")
	directory := newContentDirectory(g)
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	policy, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)
	site := NewSiteHandler(SiteHandlerConfig{
		Policy: policy, Content: g, Versions: &trackedVersions{versions: map[string][]string{origin: {origin, latest}}},
		ContentScope: "any", RootMaxAge: time.Minute,
	})

	paths := []struct {
		path, body, outpoint string
		wantStatus           int
		siteLocation         string
		directoryLocation    string
	}{
		{path: "/%C3%BCber%20uns/index.html", body: "decoded entry", outpoint: decodedOutpoint, wantStatus: http.StatusOK},
		{path: "/%25C3%25BCber%2520uns/index.html", body: "literal percent entry", outpoint: literalOutpoint, wantStatus: http.StatusOK},
		{path: "/%C3%BCber%20uns", wantStatus: http.StatusMovedPermanently,
			siteLocation: "/%C3%BCber%20uns/", directoryLocation: "/content/" + latest + "/%C3%BCber%20uns/"},
		{path: "/%25C3%25BCber%2520uns", wantStatus: http.StatusMovedPermanently,
			siteLocation: "/%25C3%25BCber%2520uns/", directoryLocation: "/content/" + latest + "/%25C3%25BCber%2520uns/"},
	}
	for _, tc := range paths {
		siteResponse := requestSite(site, tc.path, nil)
		directoryResponse := requestDirectory(directory, "/content/"+latest+tc.path, nil)
		for name, response := range map[string]*httptest.ResponseRecorder{"site": siteResponse, "directory": directoryResponse} {
			if response.Code != tc.wantStatus {
				t.Fatalf("%s %s = %d %q", name, tc.path, response.Code, response.Body.String())
			}
			if tc.body != "" && (response.Body.String() != tc.body || response.Header().Get(outpointHeader) != tc.outpoint) {
				t.Fatalf("%s %s = %q from %q, want %q from %q", name, tc.path, response.Body.String(), response.Header().Get(outpointHeader), tc.body, tc.outpoint)
			}
			wantLocation := tc.siteLocation
			if name == "directory" {
				wantLocation = tc.directoryLocation
			}
			if wantLocation != "" && response.Header().Get("Location") != wantLocation {
				t.Fatalf("%s %s location = %q, want %q", name, tc.path, response.Header().Get("Location"), wantLocation)
			}
		}
	}
	roots := SiteMapRootExpander(siteMapContentType, latestBody)
	counts := map[string]int{}
	for _, outpoint := range roots {
		counts[outpoint]++
	}
	if counts[decodedOutpoint] != 1 || counts[literalOutpoint] != 1 || len(roots) != 24 {
		t.Fatalf("unique roots = %d, decoded = %d, literal = %d", len(roots), counts[decodedOutpoint], counts[literalOutpoint])
	}
}

var _ directoryContent = (*directoryGraph)(nil)
