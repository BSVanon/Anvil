package content

import (
	"net/http"
	"net/url"
	"strings"
)

const directoryContentType = "ord-fs/json"

// redirectDirectoryIndex redirects a bare ORDFS directory inscription to its
// index path. The raw query key opts out without changing the raw response.
func redirectDirectoryIndex(w http.ResponseWriter, r *http.Request, contentType string) bool {
	if !directoryRedirectRequested(r, contentType) {
		return false
	}
	location := (&url.URL{
		Path:       strings.TrimSuffix(r.URL.Path, "/") + "/index.html",
		RawQuery:   r.URL.RawQuery,
		ForceQuery: r.URL.ForceQuery,
	}).String()
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", ImmutableCacheControl)
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	http.Redirect(w, r, location, http.StatusFound)
	return true
}

func directoryRedirectRequested(r *http.Request, contentType string) bool {
	base, _, _ := strings.Cut(contentType, ";")
	return !r.URL.Query().Has("raw") && strings.EqualFold(strings.TrimSpace(base), directoryContentType)
}
