package gateway

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/ordtrack/ordtracktest"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type fixedDirectoryIndex struct {
	outpoints map[string]bool
	origins   map[string]bool
}

func (x *fixedDirectoryIndex) Has(outpoint string) bool     { return x.outpoints[outpoint] }
func (x *fixedDirectoryIndex) HasOrigin(origin string) bool { return x.origins[origin] }
func (x *fixedDirectoryIndex) Status() content.IndexStatus  { return content.IndexStatus{Warm: true} }

type realDirectoryFixture struct {
	server                *content.Server
	directory             *ContentDirectory
	mux                   *http.ServeMux
	origin, latest, entry string
	noInscription         string
}

func newRealDirectoryFixture(t *testing.T) *realDirectoryFixture {
	t.Helper()
	wallet := ordtracktest.NewWallet(t)
	entryTx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("text/html", []byte("latest entry"))})
	entry := entryTx.TxID().String() + "_0"
	oldEntryTx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription("text/html", []byte("old entry"))})
	oldEntry := oldEntryTx.TxID().String() + "_0"
	originTx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription(siteMapContentType,
		siteMapJSON(siteMapPair("index.html", oldEntry)))})
	latestTx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Inscription(siteMapContentType,
		siteMapJSON(siteMapPair("index.html", entry), siteMapPair("docs/index.html", entry)))})
	plainTx := wallet.Fund(ordtracktest.Out{Sats: 1, Script: wallet.Lock()})

	f := &realDirectoryFixture{
		origin: originTx.TxID().String() + "_0", latest: latestTx.TxID().String() + "_0",
		entry: entry, noInscription: plainTx.TxID().String() + "_0",
	}
	txs := []*transaction.Transaction{entryTx, oldEntryTx, originTx, latestTx, plainTx}
	f.server = content.NewServer("", newRawTxs(txs...), nil, nil)
	f.server.SetVersions(&trackedVersions{
		versions:  map[string][]string{f.origin: {f.origin, f.latest}},
		immutable: map[string]bool{f.origin: true, f.latest: true},
	}, 30*time.Second)
	f.directory = NewContentDirectory(f.server)
	f.mux = http.NewServeMux()
	f.mux.HandleFunc("GET /content/{origin}", f.server.ServeContent)
	f.mux.Handle("GET /content/{origin}/{path...}", f.directory)
	return f
}

func (f *realDirectoryFixture) get(target string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	f.mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	return recorder
}

func TestContentDirectoryUsesRealContentGate(t *testing.T) {
	f := newRealDirectoryFixture(t)
	index := &fixedDirectoryIndex{outpoints: map[string]bool{}, origins: map[string]bool{}}
	f.server.SetServePolicy(content.ServeScoped, index)

	mapRefused := f.get("/content/" + f.origin + "/")
	mapDirect := f.get("/content/" + f.origin + "?raw")
	if mapRefused.Code != mapDirect.Code || mapRefused.Body.String() != mapDirect.Body.String() {
		t.Fatalf("map gate differs: directory %d %q, direct %d %q", mapRefused.Code, mapRefused.Body.String(), mapDirect.Code, mapDirect.Body.String())
	}

	index.outpoints[f.origin] = true
	entryRefused := f.get("/content/" + f.origin + "/")
	directEntryRefused := f.get("/content/" + f.entry)
	if entryRefused.Code != directEntryRefused.Code || entryRefused.Body.String() != directEntryRefused.Body.String() ||
		!reflect.DeepEqual(entryRefused.Header(), directEntryRefused.Header()) {
		t.Fatalf("plain entry gate differs: directory %d %v %q, direct %d %v %q",
			entryRefused.Code, entryRefused.Header(), entryRefused.Body.String(),
			directEntryRefused.Code, directEntryRefused.Header(), directEntryRefused.Body.String())
	}

	delete(index.outpoints, f.origin)
	index.origins[f.origin] = true
	versionEntryRefused := f.get("/content/" + f.origin + ":1/")
	if versionEntryRefused.Code != directEntryRefused.Code || versionEntryRefused.Body.String() != directEntryRefused.Body.String() ||
		!reflect.DeepEqual(versionEntryRefused.Header(), directEntryRefused.Header()) {
		t.Fatalf("version entry gate differs: directory %d %v %q, direct %d %v %q",
			versionEntryRefused.Code, versionEntryRefused.Header(), versionEntryRefused.Body.String(),
			directEntryRefused.Code, directEntryRefused.Header(), directEntryRefused.Body.String())
	}

	index.outpoints[f.entry] = true
	for _, target := range []string{
		"/content/" + f.origin + ":-1/",
		"/content/" + f.origin + "/?seq=-1",
	} {
		got := f.get(target)
		if got.Code != http.StatusOK || got.Body.String() != "latest entry" || got.Header().Get(siteMapHeader) != f.latest {
			t.Fatalf("origin-admitted %s = %d %v %q", target, got.Code, got.Header(), got.Body.String())
		}
	}

	f.server.SetServePolicy(content.ServeOff, nil)
	for _, paths := range [][2]string{
		{"/content/" + f.origin + "/", "/content/" + f.origin + "?raw"},
		{"/content/" + f.origin + ":-1/", "/content/" + f.origin + ":-1?raw"},
	} {
		directoryOff, directOff := f.get(paths[0]), f.get(paths[1])
		if directoryOff.Code != directOff.Code || directoryOff.Body.String() != directOff.Body.String() {
			t.Fatalf("off gate differs: directory %d %q, direct %d %q", directoryOff.Code, directoryOff.Body.String(), directOff.Code, directOff.Body.String())
		}
	}
}

func TestContentDirectoryRealVersionsHeadersAndCache(t *testing.T) {
	f := newRealDirectoryFixture(t)
	for _, tc := range []struct {
		name, target, cache string
	}{
		{"query latest", "/content/" + f.origin + "/?seq=-1", "no-store"},
		{"path latest", "/content/" + f.origin + ":-1/", "no-store"},
		{"query explicit", "/content/" + f.origin + "/?seq=1", content.VersionImmutableCacheControl},
		{"path explicit", "/content/" + f.origin + ":1/", content.VersionImmutableCacheControl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := f.get(tc.target)
			if got.Code != http.StatusOK || got.Body.String() != "latest entry" ||
				got.Header().Get("Cache-Control") != tc.cache || got.Header().Get(content.OriginHeader) != f.origin ||
				got.Header().Get(content.OrdSeqHeader) != "1" || got.Header().Get(outpointHeader) != f.entry {
				t.Fatalf("response = %d %v %q", got.Code, got.Header(), got.Body.String())
			}
			for _, name := range []string{content.OriginHeader, content.OrdSeqHeader} {
				if !headerListHas(got.Header().Get("Access-Control-Expose-Headers"), name) {
					t.Fatalf("exposed headers omit %s: %q", name, got.Header().Get("Access-Control-Expose-Headers"))
				}
			}
		})
	}

	for _, target := range []string{
		"/content/" + f.origin + "/docs?seq=1",
		"/content/" + f.origin + ":1/docs",
	} {
		got := f.get(target)
		if got.Code != http.StatusMovedPermanently || got.Header().Get("Cache-Control") != content.VersionImmutableCacheControl ||
			got.Header().Get("Location") != strings.Replace(target, "docs", "docs/", 1) {
			t.Fatalf("redirect %s = %d %v", target, got.Code, got.Header())
		}
	}
}

func TestContentDirectoryRealNotFoundResponses(t *testing.T) {
	f := newRealDirectoryFixture(t)
	plain := f.get("/content/" + f.origin + "/missing")
	if plain.Code != http.StatusNotFound || plain.Body.String() != "404 page not found\n" || plain.Header().Get("Cache-Control") != content.ImmutableCacheControl {
		t.Fatalf("plain map 404 = %d %v %q", plain.Code, plain.Header(), plain.Body.String())
	}
	nonMap := f.get("/content/" + f.entry + "/x")
	if nonMap.Code != http.StatusNotFound || nonMap.Header().Get("Cache-Control") != "" {
		t.Fatalf("non-map = %d %v %q", nonMap.Code, nonMap.Header(), nonMap.Body.String())
	}
	if _, cached := f.directory.cache.get(f.entry); cached {
		t.Fatal("API directory cache retained a non-map verdict")
	}
	noInscription := f.get("/content/" + f.noInscription + "/x")
	if noInscription.Code != http.StatusNotFound || noInscription.Body.String() != "parse inscription: no inscription found in output 0\n" ||
		noInscription.Header().Get("Cache-Control") != "" {
		t.Fatalf("no-inscription map = %d %v %q", noInscription.Code, noInscription.Header(), noInscription.Body.String())
	}
	if _, cached := f.directory.cache.get(f.noInscription); cached {
		t.Fatal("API directory cache retained a not-found verdict")
	}
}
