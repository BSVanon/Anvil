package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"strconv"

	"github.com/BSVanon/Anvil/internal/content"
)

type directoryContent interface {
	contentFetcher
	ResolveDirectoryPointer(http.ResponseWriter, *http.Request, string) (content.DirectoryPointer, bool)
	GateOutpoint(http.ResponseWriter, string) (string, bool)
}

// ContentDirectory serves ORDFS directory paths on the API /content host.
// Its cache is also the resolver used by /app redirects.
type ContentDirectory struct {
	content directoryContent
	paths   *SiteHandler
	cache   *siteMapCache
}

// NewContentDirectory builds an API directory handler over the node's shared
// content server. A nil content server disables the handler and resolver.
func NewContentDirectory(source *content.Server) *ContentDirectory {
	return newContentDirectory(source)
}

// SetLoadHooksForTest observes callers attaching and the shared fetch context.
func (d *ContentDirectory) SetLoadHooksForTest(attached func(), fetchContext func(context.Context)) {
	if d != nil && d.cache != nil {
		d.cache.testHooks = &siteMapLoadTestHooks{attached: attached, fetchContext: fetchContext}
	}
}

func newContentDirectory(source directoryContent) *ContentDirectory {
	if source == nil {
		return nil
	}
	if value := reflect.ValueOf(source); value.Kind() == reflect.Pointer && value.IsNil() {
		return nil
	}
	cache := newSiteMapCache(source)
	return &ContentDirectory{
		content: source,
		cache:   cache,
		paths: &SiteHandler{
			content:  source,
			counters: &Counters{},
			logger:   slog.Default(),
			siteMaps: cache,
		},
	}
}

// ServeHTTP serves GET /content/{origin}/{path...}. The mux supplies decoded
// wildcard values, including an empty path for the trailing-slash form.
func (d *ContentDirectory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if d == nil || d.content == nil {
		http.NotFound(w, r)
		return
	}
	pointer, ok := d.content.ResolveDirectoryPointer(w, r, r.PathValue("origin"))
	if !ok {
		return
	}
	mapOutpoint := pointer.Outpoint
	result := d.cache.loadAPI(r.Context(), mapOutpoint)
	if result.waitCancelled {
		return
	}
	if result.fetchError != "" {
		if result.fetchError == "fetch failed" && pointer.RefuseMapFetch(w) {
			slog.Warn("gateway directory map fetch failed")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, result.fetchError, http.StatusBadGateway)
		return
	}
	if result.notFound != "" {
		http.Error(w, result.notFound, http.StatusNotFound)
		return
	}
	if !result.Present {
		http.NotFound(w, r)
		return
	}
	prepare := func(header http.Header, includeContentIDs bool) {
		header.Set("Access-Control-Allow-Origin", "*")
		mergeExposeHeaders(header, outpointHeader, siteMapHeader)
		if pointer.Versioned {
			mergeExposeHeaders(header, content.OriginHeader, content.OrdSeqHeader)
		}
		header.Set("Cache-Control", pointer.CacheControl)
		if !includeContentIDs {
			return
		}
		header.Set(siteMapHeader, mapOutpoint)
		if pointer.Versioned {
			header.Set(content.OriginHeader, pointer.Origin)
			header.Set(content.OrdSeqHeader, strconv.Itoa(pointer.OrdSeq))
		}
	}
	if !result.Valid {
		prepare(w.Header(), false)
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "invalid site map", http.StatusBadGateway)
		return
	}
	d.paths.routeSiteMap(w, r, result, siteMapRoute{
		path:         r.PathValue("path"),
		basePath:     "/content/" + r.PathValue("origin") + "/",
		cacheControl: pointer.CacheControl,
		gate:         d.content.GateOutpoint,
		refuseFetch:  pointer.RefuseMemberFetch,
		prepare:      prepare,
		apiErrors:    true,
	})
}

// IndexEntry reports a valid directory with an index entry. It preserves the
// bounded resolver contract used by /app while sharing this handler's cache.
func (d *ContentDirectory) IndexEntry(ctx context.Context, outpoint string) (string, bool) {
	if d == nil || d.cache == nil || d.content == nil {
		return "", false
	}
	if _, _, ok := splitOutpoint(outpoint); !ok {
		return "", false
	}
	pointer, ok := d.content.ResolveDirectoryPointer(newDiscardResponse(), &http.Request{URL: &url.URL{}}, outpoint+":-1")
	if !ok {
		return "", false
	}
	result := d.cache.loadAPI(ctx, pointer.Outpoint)
	if !result.Valid {
		return "", false
	}
	entry, ok := result.byPath["index.html"]
	return entry, ok
}

type discardResponse struct{ header http.Header }

func newDiscardResponse() *discardResponse                { return &discardResponse{header: make(http.Header)} }
func (w *discardResponse) Header() http.Header            { return w.header }
func (w *discardResponse) Write(body []byte) (int, error) { return len(body), nil }
func (w *discardResponse) WriteHeader(int)                {}
