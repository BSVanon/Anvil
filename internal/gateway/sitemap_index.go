package gateway

import (
	"context"
	"reflect"
)

// SiteMapIndexResolver finds the home-page outpoint for ORDFS site maps. It
// uses the gateway's site-map cache implementation (same parser, bounds and
// detached fetch) with its own cache instance.
type SiteMapIndexResolver struct {
	cache *siteMapCache
}

// NewSiteMapIndexResolver creates a resolver backed by content's shared
// inscription fetcher. Without a fetcher (nil, or a typed nil pointer) it
// returns nil, and a nil resolver resolves nothing.
func NewSiteMapIndexResolver(content contentFetcher) *SiteMapIndexResolver {
	if content == nil {
		return nil
	}
	if v := reflect.ValueOf(content); v.Kind() == reflect.Pointer && v.IsNil() {
		return nil
	}
	return &SiteMapIndexResolver{cache: newSiteMapCache(content)}
}

// IndexEntry returns a site's index.html outpoint when outpoint is a valid
// ORDFS site map containing that entry. All other results, including fetch
// failures and caller cancellation, return false.
func (r *SiteMapIndexResolver) IndexEntry(ctx context.Context, outpoint string) (string, bool) {
	if r == nil || r.cache == nil {
		return "", false
	}
	if _, _, ok := splitOutpoint(outpoint); !ok {
		return "", false
	}
	result := r.cache.load(ctx, outpoint)
	if !result.Valid {
		return "", false
	}
	entry, ok := result.byPath["index.html"]
	return entry, ok
}
