package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/gateway"
)

type redirectContentSource struct {
	mu        sync.Mutex
	raw       goldenRaw
	errors    map[string]error
	blockTxID string
	started   chan struct{}
	release   chan struct{}
	fetchCtx  context.Context
	startOnce sync.Once
	calls     map[string]int
}

func (s *redirectContentSource) FetchRawTx(txid string) (string, error) {
	s.mu.Lock()
	if s.calls == nil {
		s.calls = make(map[string]int)
	}
	s.calls[txid]++
	raw, err := s.raw[txid], s.errors[txid]
	blocked := txid == s.blockTxID && s.release != nil
	fetchCtx := s.fetchCtx
	s.mu.Unlock()
	if blocked {
		if fetchCtx == nil {
			fetchCtx = context.Background()
		}
		s.startOnce.Do(func() { close(s.started) })
		select {
		case <-fetchCtx.Done():
			return "", fetchCtx.Err()
		case <-s.release:
		}
	}
	if err != nil {
		return "", err
	}
	if raw == "" {
		return "", errors.New("unavailable")
	}
	return raw, nil
}

func (s *redirectContentSource) setFetchContext(ctx context.Context) {
	s.mu.Lock()
	s.fetchCtx = ctx
	s.mu.Unlock()
}

func (s *redirectContentSource) fetchContextErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetchCtx.Err()
}

func (s *redirectContentSource) callCount(txid string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[txid]
}

func (s *redirectContentSource) totalCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, calls := range s.calls {
		total += calls
	}
	return total
}

func newRedirectDirectory(source content.TxSource, versions map[string][]string) *gateway.ContentDirectory {
	server := content.NewServer("", source, nil, nil)
	server.SetVersions(goldenVersions{versions: versions, content: map[string]string{}, stable: map[string]bool{}}, time.Second)
	return gateway.NewContentDirectory(server)
}

func seedRedirectListing(t *testing.T, srv *Server, name, origin string) {
	t.Helper()
	seedEnvelopeAt(t, srv.envelopeStore, "anvil:catalog", `{"name":"`+name+`","content_origin":"`+origin+`"}`, time.Now().Unix(), nil)
}

func TestAppRedirectOpensSiteMapDirectory(t *testing.T) {
	index := strings.Repeat("b", 64) + "_1"
	mapTx, mapHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+index+`"}`))
	mapOut := mapTx + "_0"
	source := &redirectContentSource{raw: goldenRaw{mapTx: mapHex}}
	srv := contentGoldenNode(t, source, false)
	srv.ContentServer().SetVersions(goldenVersions{
		versions: map[string][]string{mapOut: {mapOut}}, content: map[string]string{}, stable: map[string]bool{},
	}, time.Second)
	srv.publicURL = "https://node.example"
	srv.WireContentServe(context.Background(), &config.Config{Content: config.ContentConfig{Serve: config.ContentServeAll}}, slog.Default(), nil)
	seedRedirectListing(t, srv, "demo", mapOut)
	for range 8 {
		w := getAsClient(t, srv, "/app/demo", nil)
		if w.Code != 302 || w.Header().Get("Location") != "https://node.example/content/"+mapOut+":-1/" {
			t.Fatalf("site-map redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	}
	if srv.siteMapIndexResolver != srv.contentDirectory {
		t.Fatal("WireContentServe did not install the production content directory resolver")
	}
	if got := source.callCount(mapTx); got != 1 {
		t.Fatalf("site map fetched %d times, want once", got)
	}
}

func TestAppRedirectFallsBackWhenIndexDoesNotResolve(t *testing.T) {
	notMapTx, notMapHex := goldenTx(goldenOrd("text/plain", "plain"))
	invalidTx, invalidHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":1}`))
	noIndexTx, noIndexHex := goldenTx(goldenOrd("ord-fs/json", `{"about.html":"`+strings.Repeat("a", 64)+`_0"}`))
	errorTx := strings.Repeat("c", 64)
	for _, tc := range []struct {
		name, txid, raw string
		fetchErr        error
	}{
		{"not a map", notMapTx, notMapHex, nil},
		{"invalid map", invalidTx, invalidHex, nil},
		{"no index", noIndexTx, noIndexHex, nil},
		{"fetch error", errorTx, "", errors.New("unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := tc.txid + "_0"
			source := &redirectContentSource{raw: goldenRaw{tc.txid: tc.raw}, errors: map[string]error{tc.txid: tc.fetchErr}}
			srv := testServer(t)
			srv.siteMapIndexResolver = newRedirectDirectory(source, map[string][]string{origin: {origin}})
			seedRedirectListing(t, srv, "demo", origin)
			w := getAsClient(t, srv, "/app/demo", nil)
			if w.Code != 302 || w.Header().Get("Location") != "/content/"+origin || w.Body.Len() == 0 {
				t.Fatalf("fallback redirect = %d to %q", w.Code, w.Header().Get("Location"))
			}
		})
	}
}

func TestAppRedirectRetriesSiteMapFetchFailures(t *testing.T) {
	origin := strings.Repeat("4", 64) + "_0"
	txid := strings.TrimSuffix(origin, "_0")
	source := &redirectContentSource{errors: map[string]error{txid: errors.New("unavailable")}}
	srv := testServer(t)
	srv.siteMapIndexResolver = newRedirectDirectory(source, map[string][]string{origin: {origin}})
	seedRedirectListing(t, srv, "demo", origin)
	for range 2 {
		w := getAsClient(t, srv, "/app/demo", nil)
		if w.Code != 302 || w.Header().Get("Location") != "/content/"+origin {
			t.Fatalf("failed-fetch redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	}
	if got := source.callCount(txid); got != 2 {
		t.Fatalf("failed map fetches = %d, want 2", got)
	}
}

func TestContentDirectoryIndexEntryUsesLatestVersion(t *testing.T) {
	index := strings.Repeat("5", 64) + "_0"
	mapScript := goldenOrd("ord-fs/json", `{"index.html":"`+index+`"}`)
	plainScript := goldenOrd("text/plain", "plain")
	for _, tc := range []struct {
		name                       string
		originScript, latestScript []byte
		wantDirectory              bool
	}{
		{"origin map latest plain", mapScript, plainScript, false},
		{"origin plain latest map", plainScript, mapScript, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originTx, originHex := goldenTx(tc.originScript)
			latestTx, latestHex := goldenTx(tc.latestScript)
			origin, latest := originTx+"_0", latestTx+"_0"
			source := &redirectContentSource{raw: goldenRaw{originTx: originHex, latestTx: latestHex}}
			srv := testServer(t)
			srv.siteMapIndexResolver = newRedirectDirectory(source, map[string][]string{origin: {origin, latest}})
			seedRedirectListing(t, srv, "demo", origin)
			got := getAsClient(t, srv, "/app/demo", nil)
			want := "/content/" + origin
			if tc.wantDirectory {
				want += ":-1/"
			}
			if got.Code != http.StatusFound || got.Header().Get("Location") != want {
				t.Fatalf("redirect = %d to %q, want %q", got.Code, got.Header().Get("Location"), want)
			}
		})
	}
}

func TestContentDirectoryIndexEntryProductionEdges(t *testing.T) {
	source := &redirectContentSource{}
	directory := newRedirectDirectory(source, map[string][]string{})
	if _, ok := directory.IndexEntry(context.Background(), "not-an-outpoint"); ok || source.totalCalls() != 0 {
		t.Fatalf("invalid outpoint resolved=%v after %d fetches", ok, source.totalCalls())
	}
	if gateway.NewContentDirectory(nil) != nil {
		t.Fatal("nil content server produced a resolver")
	}
	var typedNil *content.Server
	if gateway.NewContentDirectory(typedNil) != nil {
		t.Fatal("typed-nil content server produced a resolver")
	}
}

func TestContentDirectoryIndexEntryHonoursCallerBound(t *testing.T) {
	index := strings.Repeat("6", 64) + "_0"
	mapTx, mapHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+index+`"}`))
	origin := mapTx + "_0"
	source := &redirectContentSource{
		raw: goldenRaw{mapTx: mapHex}, blockTxID: mapTx,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	directory := newRedirectDirectory(source, map[string][]string{origin: {origin}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	result := make(chan bool, 1)
	go func() {
		_, ok := directory.IndexEntry(ctx, origin)
		result <- ok
	}()
	<-source.started
	select {
	case ok := <-result:
		if ok {
			t.Fatal("bounded lookup resolved before blocked fetch completed")
		}
	case <-time.After(time.Second):
		t.Fatal("caller wait bound was not honoured")
	}
	close(source.release)
	if _, ok := directory.IndexEntry(context.Background(), origin); !ok {
		t.Fatal("detached fetch did not complete and warm the map cache")
	}
}

func TestAppTimeoutDoesNotCancelConcurrentDirectoryFetch(t *testing.T) {
	entryTx, entryHex := goldenTx(goldenOrd("text/html", "home"))
	entry := entryTx + "_0"
	mapTx, mapHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+entry+`"}`))
	origin := mapTx + "_0"
	source := &redirectContentSource{
		raw: goldenRaw{mapTx: mapHex, entryTx: entryHex}, blockTxID: mapTx,
		started: make(chan struct{}), release: make(chan struct{}),
	}
	directory := newRedirectDirectory(source, map[string][]string{origin: {origin}})
	attached := make(chan struct{})
	directory.SetLoadHooksForTest(func() { attached <- struct{}{} }, source.setFetchContext)
	srv := testServer(t)
	srv.siteMapIndexResolver = directory
	srv.siteMapIndexTimeout = time.Minute
	seedRedirectListing(t, srv, "demo", origin)

	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()
	appResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/app/demo", nil).WithContext(appCtx)
		request.Host = "localhost"
		srv.Handler().ServeHTTP(recorder, request)
		appResult <- recorder
	}()
	<-source.started
	<-attached
	mux := http.NewServeMux()
	mux.Handle("GET /content/{origin}/{path...}", directory)
	directoryResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/content/"+origin+":-1/", nil))
		directoryResult <- recorder
	}()
	<-attached
	cancelApp()
	app := <-appResult
	if app.Code != http.StatusFound || app.Header().Get("Location") != "/content/"+origin || app.Body.Len() == 0 {
		t.Fatalf("timed-out app response = %d %v %q", app.Code, app.Header(), app.Body.String())
	}
	if err := source.fetchContextErr(); err != nil {
		t.Fatalf("joined fetch context cancelled with app request: %v", err)
	}
	close(source.release)
	dir := <-directoryResult
	if dir.Code != http.StatusOK || dir.Body.String() != "home" || dir.Header().Get("Cache-Control") != "no-store" ||
		dir.Header().Get("X-Site-Map") != origin || dir.Header().Get("X-Outpoint") != entry {
		t.Fatalf("joined directory response = %d %v %q", dir.Code, dir.Header(), dir.Body.String())
	}
	warmed := getAsClient(t, srv, "/app/demo", nil)
	if warmed.Code != http.StatusFound || warmed.Header().Get("Location") != "/content/"+origin+":-1/" || warmed.Body.Len() == 0 {
		t.Fatalf("warmed app response = %d %v %q", warmed.Code, warmed.Header(), warmed.Body.String())
	}
	if got := source.callCount(mapTx); got != 1 {
		t.Fatalf("shared map fetches = %d, want 1", got)
	}
}

func TestExplorerRedirectResolvesCatalogAndFallbackSiteMaps(t *testing.T) {
	index := strings.Repeat("e", 64) + "_0"
	mapTx, mapHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+index+`"}`))
	mapOut := mapTx + "_0"
	fallbackIndex := strings.Repeat("1", 64) + "_0"
	fallbackTx, fallbackHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+fallbackIndex+`"}`))
	fallback := fallbackTx + "_0"
	t.Run("catalog", func(t *testing.T) {
		key, publisher := newCatalogSigner(t)
		srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.ExplorerPublisher = publisher })
		srv.siteMapIndexResolver = newRedirectDirectory(&redirectContentSource{raw: goldenRaw{mapTx: mapHex}}, map[string][]string{mapOut: {mapOut}})
		seedCatalogPublisher(t, srv, key, config.ExplorerCatalogName, mapOut, time.Now().Unix(), false)
		w := getAsClient(t, srv, "/explorer", nil)
		if w.Code != 302 || w.Header().Get("Location") != "/content/"+mapOut+":-1/" {
			t.Fatalf("catalog explorer redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	})
	t.Run("configured fallback", func(t *testing.T) {
		srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.ExplorerOrigin = fallback })
		srv.siteMapIndexResolver = newRedirectDirectory(&redirectContentSource{raw: goldenRaw{fallbackTx: fallbackHex}}, map[string][]string{fallback: {fallback}})
		w := getAsClient(t, srv, "/explorer", nil)
		if w.Code != 302 || w.Header().Get("Location") != "/content/"+fallback+":-1/" {
			t.Fatalf("fallback explorer redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	})
}

func TestAppRedirectSkipsLookupWhenContentServingIsOff(t *testing.T) {
	origin := strings.Repeat("2", 64) + "_0"
	source := &redirectContentSource{}
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.P2PTxSource = source })
	srv.WireContentServe(context.Background(), &config.Config{Content: config.ContentConfig{Serve: config.ContentServeOff}}, slog.Default(), nil)
	seedRedirectListing(t, srv, "demo", origin)
	w := getAsClient(t, srv, "/app/demo", nil)
	if w.Code != 302 || w.Header().Get("Location") != "/content/"+origin {
		t.Fatalf("content-off redirect = %d to %q", w.Code, w.Header().Get("Location"))
	}
	if srv.siteMapIndexResolver != nil {
		t.Fatal("content-off server kept a site-map resolver")
	}
	if source.callCount(strings.TrimSuffix(origin, "_0")) != 0 {
		t.Fatalf("content-off redirect fetched content %d times", source.callCount(strings.TrimSuffix(origin, "_0")))
	}
}

func TestAppRedirectSkipsLookupWithoutContentSource(t *testing.T) {
	origin := strings.Repeat("3", 64) + "_0"
	txid := strings.TrimSuffix(origin, "_0")
	source := &redirectContentSource{}
	srv := testServer(t)
	srv.contentServer = nil
	srv.siteMapIndexResolver = newRedirectDirectory(source, map[string][]string{origin: {origin}})
	seedRedirectListing(t, srv, "demo", origin)
	w := getAsClient(t, srv, "/app/demo", nil)
	if w.Code != 302 || w.Header().Get("Location") != "/content/"+origin || source.callCount(txid) != 0 {
		t.Fatalf("no-content redirect = %d to %q after %d lookups", w.Code, w.Header().Get("Location"), source.callCount(txid))
	}
}

func TestAppRedirectUsesIsolatedOriginForMapAndSingle(t *testing.T) {
	index := strings.Repeat("8", 64) + "_0"
	mapTx, mapHex := goldenTx(goldenOrd("ord-fs/json", `{"index.html":"`+index+`"}`))
	mapOut := mapTx + "_0"
	singleTx, singleHex := goldenTx(goldenOrd("text/plain", "single"))
	singleOut := singleTx + "_0"
	for _, tc := range []struct {
		name, outpoint, raw, suffix string
	}{
		{"map", mapOut, mapHex, "/"},
		{"single", singleOut, singleHex, "/content/" + singleOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t)
			srv.isolatedHost = isolatedTestParent
			srv.publicURL = "https://node.example"
			txid := strings.SplitN(tc.outpoint, "_", 2)[0]
			source := &redirectContentSource{raw: goldenRaw{txid: tc.raw}}
			srv.siteMapIndexResolver = newRedirectDirectory(source, map[string][]string{tc.outpoint: {tc.outpoint}})
			seedRedirectListing(t, srv, "demo", tc.outpoint)
			got := getAsClient(t, srv, "/app/demo", nil)
			want := "https://" + isolatedTestLabel(t, tc.outpoint) + "." + isolatedTestParent + tc.suffix
			if got.Code != http.StatusFound || got.Header().Get("Location") != want {
				t.Fatalf("redirect = %d to %q, want %q", got.Code, got.Header().Get("Location"), want)
			}
		})
	}
}
