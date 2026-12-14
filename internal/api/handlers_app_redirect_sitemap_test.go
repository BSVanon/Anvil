package api

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gateway"
)

type redirectIndexResolver struct {
	mu      sync.Mutex
	entries map[string]string
	err     error
	wait    bool
	calls   int
}

type countingContentSource struct {
	mu    sync.Mutex
	calls int
}

type appRedirectMapResponse struct {
	body        []byte
	contentType string
	err         error
}

type appRedirectMapFetcher struct {
	mu        sync.Mutex
	responses map[string]appRedirectMapResponse
	calls     map[string]int
}

func (f *appRedirectMapFetcher) Inscription(ctx context.Context, txid string, vout int) ([]byte, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	outpoint := txid + "_" + strconv.Itoa(vout)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[outpoint]++
	response := f.responses[outpoint]
	return response.body, response.contentType, response.err
}

func (f *appRedirectMapFetcher) callCount(outpoint string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[outpoint]
}

func (s *countingContentSource) FetchRawTx(string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return "", errors.New("unavailable")
}

func (s *countingContentSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (r *redirectIndexResolver) IndexEntry(ctx context.Context, origin string) (string, bool) {
	r.mu.Lock()
	r.calls++
	entry, ok := r.entries[origin]
	err, wait := r.err, r.wait
	r.mu.Unlock()
	if wait {
		<-ctx.Done()
		return "", false
	}
	if err != nil {
		return "", false
	}
	return entry, ok
}

func (r *redirectIndexResolver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func seedRedirectListing(t *testing.T, srv *Server, name, origin string) {
	t.Helper()
	seedEnvelopeAt(t, srv.envelopeStore, "anvil:catalog", `{"name":"`+name+`","content_origin":"`+origin+`"}`, time.Now().Unix(), nil)
}

func TestAppRedirectResolvesSiteMapIndex(t *testing.T) {
	mapOut := strings.Repeat("a", 64) + "_0"
	index := strings.Repeat("b", 64) + "_1"
	srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.PublicURL = "https://node.example/" })
	fetcher := &appRedirectMapFetcher{responses: map[string]appRedirectMapResponse{
		mapOut: {body: []byte(`{"index.html":"` + index + `"}`), contentType: "ord-fs/json"},
	}, calls: make(map[string]int)}
	srv.siteMapIndexResolver = gateway.NewSiteMapIndexResolver(fetcher)
	seedRedirectListing(t, srv, "demo", mapOut)
	for range 8 {
		w := getAsClient(t, srv, "/app/demo", nil)
		if w.Code != 302 || w.Header().Get("Location") != "https://node.example/content/"+index {
			t.Fatalf("site-map redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	}
	if got := fetcher.callCount(mapOut); got != 1 {
		t.Fatalf("site map fetched %d times, want 1", got)
	}
}

func TestAppRedirectFallsBackWhenIndexDoesNotResolve(t *testing.T) {
	origin := strings.Repeat("c", 64) + "_0"
	for _, tc := range []struct {
		name     string
		resolver *redirectIndexResolver
	}{
		{"not a map", &redirectIndexResolver{}},
		{"invalid map", &redirectIndexResolver{}},
		{"no index", &redirectIndexResolver{}},
		{"fetch error", &redirectIndexResolver{err: errors.New("unavailable")}},
		{"slow fetch", &redirectIndexResolver{wait: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t)
			srv.siteMapIndexResolver = tc.resolver
			srv.siteMapIndexTimeout = 5 * time.Millisecond
			seedRedirectListing(t, srv, "demo", origin)
			w := getAsClient(t, srv, "/app/demo", nil)
			if w.Code != 302 || w.Header().Get("Location") != "/content/"+origin {
				t.Fatalf("fallback redirect = %d to %q", w.Code, w.Header().Get("Location"))
			}
		})
	}
}

func TestAppRedirectRetriesSiteMapFetchFailures(t *testing.T) {
	origin := strings.Repeat("4", 64) + "_0"
	fetcher := &appRedirectMapFetcher{responses: map[string]appRedirectMapResponse{
		origin: {err: errors.New("unavailable")},
	}, calls: make(map[string]int)}
	srv := testServer(t)
	srv.siteMapIndexResolver = gateway.NewSiteMapIndexResolver(fetcher)
	seedRedirectListing(t, srv, "demo", origin)
	for range 2 {
		w := getAsClient(t, srv, "/app/demo", nil)
		if w.Code != 302 || w.Header().Get("Location") != "/content/"+origin {
			t.Fatalf("failed-fetch redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	}
	if got := fetcher.callCount(origin); got != 2 {
		t.Fatalf("failed map fetches = %d, want 2", got)
	}
}

func TestExplorerRedirectResolvesCatalogAndFallbackSiteMaps(t *testing.T) {
	mapOut, index := strings.Repeat("d", 64)+"_0", strings.Repeat("e", 64)+"_0"
	fallback, fallbackIndex := strings.Repeat("f", 64)+"_0", strings.Repeat("1", 64)+"_0"
	t.Run("catalog", func(t *testing.T) {
		srv := testServer(t)
		srv.siteMapIndexResolver = &redirectIndexResolver{entries: map[string]string{mapOut: index}}
		seedRedirectListing(t, srv, "Anvil Explorer", mapOut)
		w := getAsClient(t, srv, "/explorer", nil)
		if w.Code != 302 || w.Header().Get("Location") != "/content/"+index {
			t.Fatalf("catalog explorer redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	})
	t.Run("configured fallback", func(t *testing.T) {
		srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.ExplorerOrigin = fallback })
		srv.siteMapIndexResolver = &redirectIndexResolver{entries: map[string]string{fallback: fallbackIndex}}
		w := getAsClient(t, srv, "/explorer", nil)
		if w.Code != 302 || w.Header().Get("Location") != "/content/"+fallbackIndex {
			t.Fatalf("fallback explorer redirect = %d to %q", w.Code, w.Header().Get("Location"))
		}
	})
}

func TestAppRedirectSkipsLookupWhenContentServingIsOff(t *testing.T) {
	origin := strings.Repeat("2", 64) + "_0"
	source := &countingContentSource{}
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
	if source.callCount() != 0 {
		t.Fatalf("content-off redirect fetched content %d times", source.callCount())
	}
}

func TestAppRedirectSkipsLookupWithoutContentSource(t *testing.T) {
	origin := strings.Repeat("3", 64) + "_0"
	resolver := &redirectIndexResolver{}
	srv := testServer(t)
	srv.contentServer = nil
	srv.siteMapIndexResolver = resolver
	seedRedirectListing(t, srv, "demo", origin)
	w := getAsClient(t, srv, "/app/demo", nil)
	if w.Code != 302 || w.Header().Get("Location") != "/content/"+origin || resolver.callCount() != 0 {
		t.Fatalf("no-content redirect = %d to %q after %d lookups", w.Code, w.Header().Get("Location"), resolver.callCount())
	}
}
