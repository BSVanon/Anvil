package gateway

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestSiteMapEntriesAndTheirReferencesEnterSiteScope(t *testing.T) {
	origin, latest := testOutpoint(1300, 0), testOutpoint(1301, 0)
	page, direct, nestedAsset := testOutpoint(1302, 0), testOutpoint(1303, 0), testOutpoint(1304, 0)
	g := newGraphContent()
	g.set(origin, "old")
	g.set(latest, string(siteMapJSON(siteMapPair("index.html", page), siteMapPair("asset.txt", direct))))
	g.setContentType(latest, siteMapContentType)
	g.set(page, "<html>"+ref(nestedAsset)+"</html>")
	g.set(direct, "direct")
	g.set(nestedAsset, "nested")
	v := &trackedVersions{versions: map[string][]string{origin: {origin, latest}}}
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)
	sh := NewSiteHandler(SiteHandlerConfig{
		Policy: p, Content: g, Versions: v, ContentScope: "site", RootExpander: SiteMapRootExpander,
	})
	for _, outpoint := range []string{page, direct, nestedAsset} {
		response := requestSite(sh, "/content/"+outpoint, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("%s scope response = %d %q", outpoint, response.Code, response.Body.String())
		}
		if response.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("site content CORS missing: %#v", response.Header())
		}
		for _, name := range []string{originHeader, outpointHeader} {
			if !headerListHas(response.Header().Get("Access-Control-Expose-Headers"), name) {
				t.Fatalf("site content does not expose %s: %#v", name, response.Header())
			}
		}
	}
}

func TestSiteMapExpansionTruncatesScopeButNotPathServing(t *testing.T) {
	origin, latest := testOutpoint(1310, 0), testOutpoint(1311, 0)
	entries := make([]string, 5)
	g := newGraphContent()
	g.set(origin, "old")
	for i := range entries {
		outpoint := testOutpoint(1320+i, 0)
		entries[i] = siteMapPair(fmt.Sprintf("p%d", i), outpoint)
		g.set(outpoint, fmt.Sprintf("page %d", i))
	}
	g.set(latest, string(siteMapJSON(entries...)))
	g.setContentType(latest, siteMapContentType)
	limits := ScopeLimits{MaxDepth: 4, MaxOutpoints: 3, MaxBytes: 1 << 20}
	result := scanScope(context.Background(), g, origin, latest, limits, scopeScanOptions{rootExpander: SiteMapRootExpander})
	if !result.truncatedBy["outpoints"] || len(result.set) != limits.MaxOutpoints {
		t.Fatalf("scope truncation = set %d reasons %v", len(result.set), result.truncatedBy)
	}

	v := &trackedVersions{versions: map[string][]string{origin: {origin, latest}}}
	lookup := &fakeTXTLookup{records: []string{"ordfs=" + origin}}
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)
	sh := NewSiteHandler(SiteHandlerConfig{
		Policy: p, Content: g, Versions: v, ContentScope: "site", ScopeLimits: limits, RootExpander: SiteMapRootExpander,
	})
	response := requestSite(sh, "/p4", nil)
	if response.Code != http.StatusOK || response.Body.String() != "page 4" {
		t.Fatalf("mapped path outside truncated scope = %d %q", response.Code, response.Body.String())
	}
}

func TestScopeIndexUsesSiteMapExpansion(t *testing.T) {
	origin, latest := testOutpoint(1340, 0), testOutpoint(1341, 0)
	page, asset := testOutpoint(1342, 0), testOutpoint(1343, 0)
	g := newGraphContent()
	g.set(origin, "old")
	g.set(latest, string(siteMapJSON(siteMapPair("index.html", page))))
	g.setContentType(latest, siteMapContentType)
	g.set(page, "<html>"+ref(asset)+"</html>")
	g.set(asset, "asset")
	v := &trackedVersions{versions: map[string][]string{origin: {origin, latest}}}
	x, _ := startIndex(t, g, v, []string{origin}, func(cfg *ScopeIndexConfig) {
		cfg.RootExpander = SiteMapRootExpander
	})
	waitIndex(t, "site-map targets", func() bool { return x.Status().Warm && x.Has(page) && x.Has(asset) })
}

func TestSiteMapCacheReusesMapsAndBoundsChurn(t *testing.T) {
	f := newSiteMapFixture()
	sh := f.handler(t, "domain site.example.org")
	for _, path := range []string{"/", "/about/", "/assets/site.css", "/missing", "/"} {
		_ = requestSite(sh, path, nil)
	}
	f.g.mu.Lock()
	mapFetches := f.g.calls[f.mapOut]
	f.g.mu.Unlock()
	if mapFetches != 1 {
		t.Fatalf("map fetched %d times, want 1", mapFetches)
	}

	nonMap := testOutpoint(1350, 0)
	g := newGraphContent()
	g.set(nonMap, "plain")
	cache := newSiteMapCache(g)
	for i := 0; i < siteMapCacheMaps+20; i++ {
		outpoint := testOutpoint(1400+i, 0)
		g.set(outpoint, "plain")
		_ = cache.load(context.Background(), outpoint)
	}
	cache.mu.Lock()
	items, bytes := len(cache.items), cache.bytes
	cache.mu.Unlock()
	if items > siteMapCacheMaps || bytes > siteMapCacheBytes {
		t.Fatalf("cache bounds exceeded: maps=%d bytes=%d", items, bytes)
	}

	lookup := &fakeTXTLookup{records: []string{"ordfs=" + nonMap}}
	p, _, _ := newTestPolicy(t, "domain site.example.org\n", lookup)
	nonMapHandler := NewSiteHandler(SiteHandlerConfig{Policy: p, Content: g, ContentScope: "any"})
	for i := 0; i < 5; i++ {
		_ = requestSite(nonMapHandler, "/unknown", nil)
	}
	g.mu.Lock()
	nonMapFetches := g.calls[nonMap]
	g.mu.Unlock()
	if nonMapFetches != 1 {
		t.Fatalf("non-map verdict fetched %d times, want 1", nonMapFetches)
	}
}

type repeatedMapFetcher struct {
	mu    sync.Mutex
	calls int
	body  []byte
}

func (f *repeatedMapFetcher) Inscription(context.Context, string, int) ([]byte, string, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.body, siteMapContentType, nil
}

func TestSiteMapCacheAccountsRetainedParsedMaps(t *testing.T) {
	entries := make([]string, siteMapMaxEntries)
	var retainedStrings int64
	for i := range entries {
		path := fmt.Sprintf("p%05d", i)
		outpoint := testOutpoint(1600+i, 0)
		entries[i] = siteMapPair(path, outpoint)
		retainedStrings += int64(len(path) + len(outpoint))
	}
	body := siteMapJSON(entries...)
	parsed := parseSiteMap(siteMapContentType, body)
	if !parsed.Valid {
		t.Fatalf("16,384-entry map is invalid: %+v", parsed.SiteMapStatus)
	}
	// This is intentionally independent of siteMapRetainedSize: 128 bytes
	// covers the retained result headers and another 128 covers every entry's
	// ordered/map string headers and map buckets.
	wantMinimum := int64(128) + retainedStrings + int64(siteMapMaxEntries)*128
	if parsed.cacheSize < wantMinimum {
		t.Fatalf("cache size %d, want at least retained estimate %d", parsed.cacheSize, wantMinimum)
	}

	cache := newSiteMapCache(&repeatedMapFetcher{body: body})
	for i := 0; i < siteMapCacheMaps+20; i++ {
		if got := cache.load(context.Background(), testOutpoint(1800+i, 0)); !got.Valid {
			t.Fatalf("cached map %d invalid: %+v", i, got.SiteMapStatus)
		}
	}
	cache.mu.Lock()
	items, bytes := len(cache.items), cache.bytes
	cache.mu.Unlock()
	if items > siteMapCacheMaps || bytes > siteMapCacheBytes {
		t.Fatalf("parsed cache bounds exceeded: maps=%d bytes=%d", items, bytes)
	}
}

func TestSiteMapCacheCachesLargeInvalidVerdict(t *testing.T) {
	body := make([]byte, siteMapCacheBytes+1)
	body[0] = '['
	fetcher := &repeatedMapFetcher{body: body}
	cache := newSiteMapCache(fetcher)
	outpoint := testOutpoint(1900, 0)
	result := cache.load(context.Background(), outpoint)
	if result.Valid || result.Error != "body too large" || result.ordered != nil || result.byPath != nil || result.data != nil || result.contentType != "" {
		t.Fatalf("large invalid verdict retained parse state: %+v", result)
	}
	if cached, ok := cache.get(outpoint); !ok || cached.cacheSize != siteMapCacheVerdictSize {
		t.Fatalf("large invalid verdict was not retained as a small cache entry: %+v", cached)
	}
	_ = cache.load(context.Background(), outpoint)
	fetcher.mu.Lock()
	calls := fetcher.calls
	fetcher.mu.Unlock()
	if calls != 1 {
		t.Fatalf("large invalid verdict fetched %d times, want 1", calls)
	}
}

type blockingMapFetcher struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
	stopped chan struct{}
	body    []byte
}

func (f *blockingMapFetcher) Inscription(ctx context.Context, _ string, _ int) ([]byte, string, error) {
	f.mu.Lock()
	f.calls++
	if f.calls == 1 {
		close(f.started)
	}
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		if f.stopped != nil {
			close(f.stopped)
		}
		return nil, "", ctx.Err()
	case <-f.release:
		return f.body, siteMapContentType, nil
	}
}

func TestAPISiteMapCacheNonMapsDoNotEvictMaps(t *testing.T) {
	mapOutpoint := testOutpoint(2100, 0)
	g := newGraphContent()
	g.set(mapOutpoint, string(siteMapJSON(siteMapPair("index.html", testOutpoint(2101, 0)))))
	g.setContentType(mapOutpoint, siteMapContentType)
	cache := newSiteMapCache(g)
	if result := cache.loadAPI(context.Background(), mapOutpoint); !result.Valid {
		t.Fatalf("initial map = %+v", result.SiteMapStatus)
	}
	for i := 0; i < siteMapCacheMaps+20; i++ {
		outpoint := testOutpoint(2200+i, 0)
		g.set(outpoint, "plain")
		g.setContentType(outpoint, "text/plain")
		if result := cache.loadAPI(context.Background(), outpoint); result.Present {
			t.Fatalf("non-map %s reported present", outpoint)
		}
	}
	if _, ok := cache.get(mapOutpoint); !ok {
		t.Fatal("non-map churn evicted the cached map")
	}
	cache.mu.Lock()
	items := len(cache.items)
	cache.mu.Unlock()
	if items != 1 {
		t.Fatalf("API cache retained %d entries, want only the map", items)
	}
}

func TestAPISiteMapCacheCancellationLeavesFetchToWarmCache(t *testing.T) {
	outpoint := testOutpoint(2300, 0)
	fetcher := &blockingMapFetcher{started: make(chan struct{}), release: make(chan struct{}), stopped: make(chan struct{}),
		body: siteMapJSON(siteMapPair("index.html", testOutpoint(2301, 0)))}
	cache := newSiteMapCache(fetcher)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan siteMapResult, 1)
	go func() { result <- cache.loadAPI(ctx, outpoint) }()
	<-fetcher.started
	cancel()
	select {
	case got := <-result:
		if !got.waitCancelled {
			t.Fatalf("cancelled load = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled API load did not return")
	}
	select {
	case <-fetcher.stopped:
		t.Fatal("one waiter cancelled the shared content fetch")
	default:
	}
	close(fetcher.release)
	if warmed := cache.loadAPI(context.Background(), outpoint); !warmed.Valid {
		t.Fatalf("completed abandoned fetch did not warm cache: %+v", warmed)
	}
}

func TestSiteMapCacheSingleflightsOneOutpoint(t *testing.T) {
	outpoint := testOutpoint(1500, 0)
	fetcher := &blockingMapFetcher{
		started: make(chan struct{}), release: make(chan struct{}),
		body: siteMapJSON(siteMapPair("index.html", testOutpoint(1501, 0))),
	}
	cache := newSiteMapCache(fetcher)
	const requests = 8
	results := make(chan siteMapResult, requests)
	for i := 0; i < requests; i++ {
		go func() { results <- cache.load(context.Background(), outpoint) }()
	}
	<-fetcher.started
	close(fetcher.release)
	for i := 0; i < requests; i++ {
		if result := <-results; !result.Valid {
			t.Fatalf("shared result invalid: %+v", result.SiteMapStatus)
		}
	}
	fetcher.mu.Lock()
	calls := fetcher.calls
	fetcher.mu.Unlock()
	if calls != 1 {
		t.Fatalf("singleflight made %d fetches", calls)
	}
}

func TestAPISiteMapCacheSharedFetchSurvivesCallerCancellation(t *testing.T) {
	outpoint := testOutpoint(2000, 0)
	fetcher := &blockingMapFetcher{
		started: make(chan struct{}), release: make(chan struct{}),
		body: siteMapJSON(siteMapPair("index.html", testOutpoint(2001, 0))),
	}
	defer func() {
		select {
		case <-fetcher.release:
		default:
			close(fetcher.release)
		}
	}()
	cache := newSiteMapCache(fetcher)
	attached := make(chan struct{})
	cache.testHooks = &siteMapLoadTestHooks{attached: func() { attached <- struct{}{} }}
	firstCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan siteMapResult, 1)
	go func() { first <- cache.loadAPI(firstCtx, outpoint) }()
	<-fetcher.started
	<-attached

	checked := make(chan struct{})
	go func() {
		cache.get(outpoint)
		close(checked)
	}()
	select {
	case <-checked:
	case <-time.After(time.Second):
		t.Fatal("cache lock held while fetching")
	}

	second := make(chan siteMapResult, 1)
	go func() {
		second <- cache.loadAPI(context.Background(), outpoint)
	}()
	<-attached
	cancel()
	select {
	case result := <-first:
		if !result.waitCancelled {
			t.Fatalf("cancelled caller result = %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled caller did not stop waiting")
	}

	close(fetcher.release)
	select {
	case result := <-second:
		if !result.Valid {
			t.Fatalf("joined caller did not receive parsed map: %+v", result.SiteMapStatus)
		}
	case <-time.After(time.Second):
		t.Fatal("joined caller did not receive shared result")
	}
	fetcher.mu.Lock()
	calls := fetcher.calls
	fetcher.mu.Unlock()
	if calls != 1 {
		t.Fatalf("detached singleflight made %d fetches", calls)
	}
}

func TestSiteMapStatus(t *testing.T) {
	good, bad, plain := testOutpoint(1510, 0), testOutpoint(1511, 0), testOutpoint(1512, 0)
	entry := testOutpoint(1513, 0)
	g := newGraphContent()
	g.set(good, string(siteMapJSON(siteMapPair("index.html", entry))))
	g.setContentType(good, siteMapContentType)
	g.set(bad, `{"a":1}`)
	g.setContentType(bad, siteMapContentType)
	g.set(plain, "plain")
	sh := &SiteHandler{siteMaps: newSiteMapCache(g)}
	if got := sh.SiteMapStatus(context.Background(), good); !got.Present || !got.Valid || got.Entries != 1 || got.Error != "" {
		t.Fatalf("good status = %+v", got)
	}
	if got := sh.SiteMapStatus(context.Background(), bad); !got.Present || got.Valid || got.Error != "non-string value" {
		t.Fatalf("bad status = %+v", got)
	}
	if got := sh.SiteMapStatus(context.Background(), plain); got.Present || got.Valid || got.Error != "" {
		t.Fatalf("plain status = %+v", got)
	}
}
