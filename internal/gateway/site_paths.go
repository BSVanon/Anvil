package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const siteMapHeader = "X-Site-Map"

// SiteMapStatus reports whether latestOutpoint is an ORDFS site map. Fetch
// failures and invalid maps use fixed reasons; raw backend errors never leave
// the gateway.
func (sh *SiteHandler) SiteMapStatus(ctx context.Context, latestOutpoint string) SiteMapStatus {
	result := sh.siteMaps.load(ctx, latestOutpoint)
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
		w.Header().Set(siteMapHeader, latest)
	}
}

func (sh *SiteHandler) serveSitePath(w http.ResponseWriter, r *http.Request, origin string, versions Versions) {
	latest, err := versions.Latest(origin)
	if err != nil {
		if errors.Is(err, ErrPinnedUnavailable) {
			http.Error(w, "pinned version unavailable", http.StatusServiceUnavailable)
			return
		}
		sh.logger.Warn("gateway latest version lookup failed", "origin", origin)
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
		w.Header().Set("ETag", etag)
		if result.fetchError == "fetch failed" {
			txid, _, _ := splitOutpoint(latest)
			sh.logger.Warn("gateway content fetch failed", "txid", txid)
		}
		http.Error(w, result.fetchError, http.StatusBadGateway)
		return
	}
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
	w.Header().Set(siteMapHeader, latest)
	if !result.Valid {
		http.Error(w, "invalid site map", http.StatusBadGateway)
		return
	}
	sh.routeSiteMap(w, r, origin, result)
}

func (sh *SiteHandler) serveNonMapRoot(w http.ResponseWriter, r *http.Request, origin, outpoint string, loaded siteMapResult) {
	etag := `"` + outpoint + `"`
	w.Header().Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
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
			sh.logger.Warn("gateway content fetch failed", "txid", txid)
			http.Error(w, "fetch failed", http.StatusBadGateway)
			return
		}
	}
	w.Header().Set(originHeader, origin)
	w.Header().Set(outpointHeader, outpoint)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(sh.rootMaxAge.Seconds())))
	_, _ = w.Write(data)
}

func (sh *SiteHandler) routeSiteMap(w http.ResponseWriter, r *http.Request, origin string, siteMap siteMapResult) {
	if r.URL.Path == "/" {
		sh.serveMapPathOr404(w, r, origin, siteMap, "index.html")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if !strings.HasSuffix(path, "/") {
		if outpoint, ok := siteMap.byPath[path]; ok {
			sh.serveMapEntry(w, r, origin, outpoint, http.StatusOK)
			return
		}
		indexKey := path + "/index.html"
		if _, ok := siteMap.byPath[indexKey]; ok {
			directory := strings.TrimSuffix(indexKey, "/index.html")
			location := (&url.URL{Path: "/" + directory + "/", RawQuery: r.URL.RawQuery, ForceQuery: r.URL.ForceQuery}).String()
			http.Redirect(w, r, location, http.StatusMovedPermanently)
			return
		}
		sh.serveMapPathOr404(w, r, origin, siteMap, "")
		return
	}
	key := strings.TrimSuffix(path, "/") + "/index.html"
	sh.serveMapPathOr404(w, r, origin, siteMap, key)
}

func (sh *SiteHandler) serveMapPathOr404(w http.ResponseWriter, r *http.Request, origin string, siteMap siteMapResult, key string) {
	if outpoint, ok := siteMap.byPath[key]; ok {
		sh.serveMapEntry(w, r, origin, outpoint, http.StatusOK)
		return
	}
	sh.counters.NotFound.Add(1)
	if outpoint, ok := siteMap.byPath["404.html"]; ok {
		sh.serveMapEntry(w, r, origin, outpoint, http.StatusNotFound)
		return
	}
	http.NotFound(w, r)
}

func (sh *SiteHandler) serveMapEntry(w http.ResponseWriter, r *http.Request, origin, outpoint string, status int) {
	txid, vout, ok := splitOutpoint(outpoint)
	if !ok {
		http.Error(w, "invalid version outpoint", http.StatusBadGateway)
		return
	}
	data, contentType, err := sh.content.Inscription(r.Context(), txid, vout)
	if err != nil {
		sh.logger.Warn("gateway content fetch failed", "txid", txid)
		http.Error(w, "fetch failed", http.StatusBadGateway)
		return
	}
	etag := `"` + outpoint + `"`
	w.Header().Set(originHeader, origin)
	w.Header().Set(outpointHeader, outpoint)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(sh.rootMaxAge.Seconds())))
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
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
