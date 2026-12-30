package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

const siteMapHeader = "X-Site-Map"

// SiteMapStatus reports whether latestOutpoint is an ORDFS site map. Fetch
// failures and invalid maps use fixed reasons; raw backend errors never leave
// the gateway.
func (sh *SiteHandler) SiteMapStatus(ctx context.Context, latestOutpoint string) SiteMapStatus {
	return sh.siteMaps.load(ctx, latestOutpoint).status()
}

func (result siteMapResult) status() SiteMapStatus {
	status := result.SiteMapStatus
	if result.fetchError != "" {
		status.Error = result.fetchError
	}
	return status
}

func (sh *SiteHandler) decorateSiteMapResponse(w http.ResponseWriter, r *http.Request, origin string, versions Versions) {
	latest, err := versions.Latest(origin)
	if err != nil {
		return
	}
	if result := sh.siteMaps.load(r.Context(), latest); result.Present {
		setSiteCORS(w.Header(), true)
	}
}

func (sh *SiteHandler) serveSitePath(w http.ResponseWriter, r *http.Request, origin string, versions Versions, entry sitesfile.Entry) {
	latest, err := versions.Latest(origin)
	if err != nil {
		if errors.Is(err, ErrPinnedUnavailable) {
			http.Error(w, "pinned version unavailable", http.StatusServiceUnavailable)
			return
		}
		sh.logger.Warn("gateway latest version lookup failed", "error_class", errclass.ErrorClass(err))
		http.Error(w, "latest version unavailable", http.StatusBadGateway)
		return
	}

	result := sh.siteMaps.load(r.Context(), latest)
	if result.waitCancelled {
		return
	}
	if result.fetchError != "" {
		etag := `"` + latest + `"`
		if r.URL.Path == "/" && etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if result.fetchError == "fetch failed" {
			sh.logger.Warn("gateway site map fetch failed")
		}
		http.Error(w, result.fetchError, http.StatusBadGateway)
		return
	}
	observation := sh.observeSiteConfig(normalizeHost(r.Host), latest, entry)
	if !result.Present {
		if r.URL.Path != "/" {
			sh.counters.NotFound.Add(1)
			http.NotFound(w, r)
			return
		}
		sh.serveNonMapRoot(w, r, origin, latest, result)
		return
	}

	setSiteCORS(w.Header(), true)
	if !result.Valid {
		http.Error(w, "invalid site map", http.StatusBadGateway)
		return
	}
	route := siteMapRoute{
		path:         strings.TrimPrefix(r.URL.Path, "/"),
		basePath:     "/",
		origin:       origin,
		cacheControl: fmt.Sprintf("public, max-age=%d", int(sh.rootMaxAge.Seconds())),
	}
	config, err := sh.loadSiteConfig(r.Context(), latest, result.byPath, entry)
	if err != nil {
		if errors.Is(err, siteConfigFetchError) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, siteConfigFetchMessage, http.StatusBadGateway)
		}
		return
	}
	sh.siteConfigIssues.finish(observation, config.Issues)
	var headers []SiteHeader
	if config.Applied {
		route.config = &config
		headers = config.HeadersFor(r.TLS != nil)
	}
	route.prepare = func(header http.Header, includeContentIDs bool) {
		if includeContentIDs {
			header.Set(siteMapHeader, latest)
		}
		for _, value := range headers {
			header.Set(value.Name, value.Value)
		}
	}
	sh.routeSiteMap(w, r, result, route)
}

// loadSiteConfig evaluates configs for eligible sites. Existing sites without
// enablement get a diagnostic from the map alone.
func (sh *SiteHandler) loadSiteConfig(ctx context.Context, mapOutpoint string, byPath map[string]string, entry sitesfile.Entry) (EffectiveSiteConfig, error) {
	if sh.siteConfigs == nil || byPath[siteConfigMapKey] == "" {
		return EffectiveSiteConfig{}, nil
	}
	if !sh.siteConfigInventory.Applies(entry, sh.siteConfigEnabled) {
		config := EffectiveSiteConfig{Listed: true}
		config.addIssue("existing_not_enabled")
		return config, nil
	}
	return sh.siteConfigs.load(ctx, mapOutpoint, byPath)
}

func (sh *SiteHandler) serveNonMapRoot(w http.ResponseWriter, r *http.Request, origin, outpoint string, loaded siteMapResult) {
	etag := `"` + outpoint + `"`
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data, contentType := loaded.data, loaded.contentType
	if contentType == "" {
		txid, vout, ok := splitOutpoint(outpoint)
		if !ok {
			http.Error(w, "invalid version outpoint", http.StatusBadGateway)
			return
		}
		var err error
		data, contentType, err = sh.content.Inscription(r.Context(), txid, vout)
		if err != nil {
			sh.logger.Warn("gateway content fetch failed", "error_class", errclass.ErrorClass(err))
			http.Error(w, "fetch failed", http.StatusBadGateway)
			return
		}
	}
	w.Header().Set(originHeader, origin)
	w.Header().Set(outpointHeader, outpoint)
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(sh.rootMaxAge.Seconds())))
	_, _ = w.Write(data)
}

type siteMapRoute struct {
	path         string
	basePath     string
	origin       string
	cacheControl string
	gate         func(http.ResponseWriter, string) (string, bool)
	prepare      func(http.Header, bool)
	config       *EffectiveSiteConfig
	refuseFetch  func(http.ResponseWriter) bool
	apiErrors    bool
}

func (sh *SiteHandler) routeSiteMap(w http.ResponseWriter, r *http.Request, siteMap siteMapResult, route siteMapRoute) {
	if route.path == "" {
		sh.serveMapPathOr404(w, r, siteMap, "index.html", route)
		return
	}
	path := route.path
	if !strings.HasSuffix(path, "/") {
		if outpoint, ok := siteMap.byPath[path]; ok {
			sh.serveMapEntry(w, r, outpoint, http.StatusOK, route)
			return
		}
		indexKey := path + "/index.html"
		if _, ok := siteMap.byPath[indexKey]; ok {
			directory := strings.TrimSuffix(indexKey, "/index.html")
			if route.prepare != nil {
				route.prepare(w.Header(), true)
			}
			location := (&url.URL{Path: route.basePath + directory + "/", RawQuery: r.URL.RawQuery, ForceQuery: r.URL.ForceQuery}).String()
			http.Redirect(w, r, location, http.StatusMovedPermanently)
			return
		}
		sh.serveMapPathOr404(w, r, siteMap, "", route)
		return
	}
	key := strings.TrimSuffix(path, "/") + "/index.html"
	sh.serveMapPathOr404(w, r, siteMap, key, route)
}

func (sh *SiteHandler) serveMapPathOr404(w http.ResponseWriter, r *http.Request, siteMap siteMapResult, key string, route siteMapRoute) {
	if outpoint, ok := siteMap.byPath[key]; ok {
		sh.serveMapEntry(w, r, outpoint, http.StatusOK, route)
		return
	}
	if route.config != nil {
		if file, ok := route.config.MatchFallback(r.URL.Path); ok {
			sh.serveMapEntry(w, r, siteMap.byPath[file], http.StatusOK, route)
			return
		}
	}
	sh.counters.NotFound.Add(1)
	if outpoint, ok := siteMap.byPath["404.html"]; ok {
		sh.serveMapEntry(w, r, outpoint, http.StatusNotFound, route)
		return
	}
	if route.prepare != nil {
		route.prepare(w.Header(), false)
	}
	http.NotFound(w, r)
}

func (sh *SiteHandler) serveMapEntry(w http.ResponseWriter, r *http.Request, outpoint string, status int, route siteMapRoute) {
	if route.gate != nil {
		var ok bool
		outpoint, ok = route.gate(w, outpoint)
		if !ok {
			return
		}
	}
	txid, vout, ok := splitOutpoint(outpoint)
	if !ok {
		if route.apiErrors {
			w.Header().Set("Cache-Control", "no-store")
		}
		http.Error(w, "invalid version outpoint", http.StatusBadGateway)
		return
	}
	data, contentType, err := sh.content.Inscription(r.Context(), txid, vout)
	if err != nil {
		if route.apiErrors {
			if message, notFound := content.NotFoundMessage(err); notFound {
				http.Error(w, message, http.StatusNotFound)
				return
			}
			if route.refuseFetch != nil && route.refuseFetch(w) {
				sh.logger.Warn("gateway content fetch failed", "error_class", errclass.ErrorClass(err))
				return
			}
			w.Header().Set("Cache-Control", "no-store")
		}
		sh.logger.Warn("gateway content fetch failed", "error_class", errclass.ErrorClass(err))
		http.Error(w, "fetch failed", http.StatusBadGateway)
		return
	}
	etag := `"` + outpoint + `"`
	notModified := etagMatches(r.Header.Get("If-None-Match"), etag)
	includeContentIDs := status == http.StatusOK || notModified
	if route.prepare != nil {
		route.prepare(w.Header(), includeContentIDs)
	}
	if includeContentIDs {
		if route.origin != "" {
			w.Header().Set(originHeader, route.origin)
		}
		w.Header().Set(outpointHeader, outpoint)
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", route.cacheControl)
	if notModified {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	_, _ = w.Write(data)
}

func setSiteCORS(header http.Header, siteMap bool) {
	header.Set("Access-Control-Allow-Origin", "*")
	names := []string{originHeader, outpointHeader}
	if siteMap {
		names = append(names, siteMapHeader)
	}
	mergeExposeHeaders(header, names...)
}

func mergeExposeHeaders(header http.Header, names ...string) {
	value := header.Get("Access-Control-Expose-Headers")
	seen := make(map[string]bool)
	for _, existing := range strings.Split(value, ",") {
		if name := strings.TrimSpace(existing); name != "" {
			seen[strings.ToLower(name)] = true
		}
	}
	for _, name := range names {
		if seen[strings.ToLower(name)] {
			continue
		}
		if value != "" {
			value += ", "
		}
		value += name
		seen[strings.ToLower(name)] = true
	}
	header.Set("Access-Control-Expose-Headers", value)
}
