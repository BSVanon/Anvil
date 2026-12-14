package gateway

import "context"

// SiteMapIndexResolver finds the home-page outpoint for ORDFS site maps.
// It shares the bounded site-map cache with the gateway site handler, so
// map verdicts are reused without a second parser or fetch path.
type SiteMapIndexResolver struct {
	cache *siteMapCache
}

// NewSiteMapIndexResolver creates a resolver backed by content's shared
// inscription fetcher.
func NewSiteMapIndexResolver(content contentFetcher) *SiteMapIndexResolver {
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
