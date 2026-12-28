package gateway

import (
	"context"
	"sync"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// Policy is the allow rule: whether a host may be served and the origin its
// TXT record names. It decides what to serve, gates certificate issuance, and
// gates version and sequence tracking scope on
// it — there is exactly one allow rule in the whole gateway mechanism, so
// every brick agrees on what is actually being served.
//
// A host is allowed when the sites file has a "domain" entry for it, or
// when the origin its TXT names has an "origin" entry. Either way, the
// TXT record is the authority for which origin is served: a listed domain
// with no valid TXT is refused, never served against a stale or assumed
// origin.
type Policy struct {
	sites    *Allowlist
	txt      *Resolver
	limitsMu sync.RWMutex
	limits   map[string]SiteScopeLimits
}

// NewPolicy builds a Policy over a sites allowlist and a TXT resolver.
func NewPolicy(sites *Allowlist, txt *Resolver) *Policy {
	return &Policy{sites: sites, txt: txt, limits: make(map[string]SiteScopeLimits)}
}

// Allowed reports whether host may be served, and the origin to serve,
// A Host with no domain entry only triggers a TXT lookup
// when the sites file lists any "origin" entries at all — otherwise an
// arbitrary Host header can never possibly match anything in the sites
// file and a lookup would be pure resolver load with no chance of a hit.
//
// The resolver's flood guard is not consulted here: it must
// only ever gate a genuine resolver cache miss, never a cached answer, so
// Resolver.Lookup itself checks it, after its own cache lookup and before
// the singleflighted network call — never ahead of the cache, the
// way this function used to. host's no-domain-entry status ("speculative"
// — can only possibly match through an "origin" entry, not an explicit
// "domain" one) still decides WHICH lookups the guard applies to; Lookup
// just decides WHEN, relative to its cache.
func (p *Policy) Allowed(ctx context.Context, host string) (origin string, ok bool) {
	origin, _, ok = p.AllowedWithPin(ctx, host)
	return origin, ok
}

// AllowedWithPin returns the selected site's local pin alongside the origin.
// A domain entry always owns its own policy; an origin entry is considered
// only for a host discovered through TXT.
func (p *Policy) AllowedWithPin(ctx context.Context, host string) (origin string, pin sitesfile.Pin, ok bool) {
	origin, pin, _, ok = p.allowedSite(ctx, host)
	return origin, pin, ok
}

// AllowedEntry returns the sites-file entry whose policy owns the host.
func (p *Policy) AllowedEntry(ctx context.Context, host string) (sitesfile.Entry, bool) {
	_, _, entry, ok := p.allowedSite(ctx, host)
	return entry, ok
}

// AllowedWithLimits returns the exact site's effective scope limits. A domain
// entry owns its override even though DNS supplies the origin it resolves to.
func (p *Policy) AllowedWithLimits(ctx context.Context, host string, base ScopeLimits) (origin string, pin sitesfile.Pin, limits ScopeLimits, ok bool) {
	origin, pin, limits, _, ok = p.allowedSiteWithLimits(ctx, host, base)
	return origin, pin, limits, ok
}

func (p *Policy) allowedSiteWithLimits(ctx context.Context, host string, base ScopeLimits) (string, sitesfile.Pin, ScopeLimits, sitesfile.Entry, bool) {
	origin, pin, entry, ok := p.allowedSite(ctx, host)
	if !ok {
		return "", sitesfile.Pin{}, ScopeLimits{}, sitesfile.Entry{}, false
	}
	p.limitsMu.RLock()
	override := p.limits[siteLimitKey(entry)]
	p.limitsMu.RUnlock()
	return origin, pin, override.effective(normalizeScopeLimits(base)), entry, true
}

func (p *Policy) allowedSite(ctx context.Context, host string) (origin string, pin sitesfile.Pin, entry sitesfile.Entry, ok bool) {
	host = normalizeHost(host)
	snap := p.sites.Snapshot()
	hasDomain := snap.HasDomain(host)
	if !hasDomain && !snap.HasAnyOrigin() {
		return "", sitesfile.Pin{}, sitesfile.Entry{}, false
	}

	origin, ok = p.txt.Lookup(ctx, host, !hasDomain)
	if !ok {
		return "", sitesfile.Pin{}, sitesfile.Entry{}, false
	}
	if hasDomain {
		return origin, snap.DomainPin(host), sitesfile.Entry{Kind: "domain", Value: host}, true
	}
	if snap.HasOrigin(origin) {
		return origin, snap.OriginPin(origin), sitesfile.Entry{Kind: "origin", Value: origin}, true
	}
	return "", sitesfile.Pin{}, sitesfile.Entry{}, false
}

// SetSiteLimits replaces the sparse limits overlay used by site resolution.
func (p *Policy) SetSiteLimits(limits map[string]SiteScopeLimits) {
	next := make(map[string]SiteScopeLimits, len(limits))
	for key, value := range limits {
		next[key] = value
	}
	p.limitsMu.Lock()
	p.limits = next
	p.limitsMu.Unlock()
}
