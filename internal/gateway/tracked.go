package gateway

import (
	"context"
	"sort"

	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// Origins returns the snapshot's "origin" entries, sorted.
func (s *Snapshot) Origins() []string {
	if s == nil {
		return nil
	}
	return sortedSet(s.origins)
}

// PinnedTrackedOrigins resolves the policy's tracked origins and the local
// selector that applies to each one. TXT only supplies the origin; it never
// supplies a selector.
func (p *Policy) PinnedTrackedOrigins(ctx context.Context, limit int) (origins []string, pins map[string]sitesfile.Pin) {
	origins, pins, _ = p.PinnedTrackedOriginsFor(ctx, p.sites.Snapshot(), limit)
	return origins, pins
}

// PinnedTrackedOriginsFor is PinnedTrackedOrigins against one immutable
// snapshot. A refresh that began before a reload can therefore be discarded
// without accidentally applying entries from two generations.
func (p *Policy) PinnedTrackedOriginsFor(ctx context.Context, snap *Snapshot, limit int) (origins []string, pins map[string]sitesfile.Pin, domainOrigins map[string]string) {
	return p.pinnedTrackedOrigins(ctx, snap, limit, p.txt.Lookup)
}

type trackedOriginLookup func(context.Context, string, bool) (string, bool)

func (p *Policy) pinnedTrackedOrigins(ctx context.Context, snap *Snapshot, limit int, lookup trackedOriginLookup) (origins []string, pins map[string]sitesfile.Pin, domainOrigins map[string]string) {
	pins = make(map[string]sitesfile.Pin)
	domainOrigins = make(map[string]string)
	admitted := make(map[string]bool)
	add := func(origin string, pin sitesfile.Pin) {
		if !admitted[origin] && len(origins) < limit {
			admitted[origin] = true
			origins = append(origins, origin)
		}
		mergePin(pins, origin, pin)
	}
	for _, origin := range snap.Origins() {
		add(origin, snap.OriginPin(origin))
	}
	for _, domain := range snap.Domains() {
		if ctx.Err() != nil {
			break
		}
		pin := snap.DomainPin(domain)
		if origin, ok := lookup(ctx, domain, false); ok {
			domainOrigins[domain] = origin
			add(origin, pin)
		} else {
			domainOrigins[domain] = ""
		}
	}
	return origins, pins, domainOrigins
}

// PinPolicyFor resolves only selectors for a synchronous sites reload. A
// domain uses the mapping last installed by the live follower; before that
// follower has seen it, a still-valid resolver cache entry is sufficient.
func (p *Policy) PinPolicyFor(ctx context.Context, snap *Snapshot, domainOrigins map[string]string) map[string]sitesfile.Pin {
	pins := make(map[string]sitesfile.Pin)
	for _, origin := range snap.Origins() {
		mergePin(pins, origin, snap.OriginPin(origin))
	}
	for _, domain := range snap.Domains() {
		if ctx.Err() != nil {
			break
		}
		pin := snap.DomainPin(domain)
		if pin.Kind == "" {
			continue
		}
		origin, seen := domainOrigins[domain]
		if !seen {
			origin, seen = p.txt.LookupCached(ctx, domain)
		}
		if seen && origin != "" {
			mergePin(pins, origin, pin)
		}
	}
	return pins
}

func mergePin(pins map[string]sitesfile.Pin, origin string, pin sitesfile.Pin) {
	if pin.Kind == "" {
		return
	}
	if previous, ok := pins[origin]; ok && previous != pin {
		// A scope selected by either pin could expose content the other
		// site hold excludes. Keep serving each host by its own entry,
		// but publish neither scope until the operator resolves it.
		pins[origin] = sitesfile.Pin{Kind: "conflict"}
	} else if !ok {
		pins[origin] = pin
	}
}

// ScopeLimitsFor maps each site's effective limits onto resolved origins for
// scoped publication. When several entries resolve to one origin, the index
// uses one entry's complete effective triple: largest outpoint limit, then
// byte limit, depth, and finally lexicographically smallest entry key.
func (p *Policy) ScopeLimitsFor(snap *Snapshot, domainOrigins map[string]string, base ScopeLimits) map[string]ScopeLimits {
	base = normalizeScopeLimits(base)
	p.limitsMu.RLock()
	overrides := make(map[string]SiteScopeLimits, len(p.limits))
	for key, value := range p.limits {
		overrides[key] = value
	}
	p.limitsMu.RUnlock()
	type selectedLimits struct {
		limits ScopeLimits
		key    string
	}
	selected := make(map[string]selectedLimits)
	merge := func(origin string, entry sitesfile.Entry) {
		if origin == "" {
			return
		}
		effective := base
		if override, exists := overrides[siteLimitKey(entry)]; exists {
			effective = override.effective(base)
		}
		key := siteLimitKey(entry)
		previous, exists := selected[origin]
		prefer := !exists || effective.MaxOutpoints > previous.limits.MaxOutpoints ||
			(effective.MaxOutpoints == previous.limits.MaxOutpoints && effective.MaxBytes > previous.limits.MaxBytes) ||
			(effective.MaxOutpoints == previous.limits.MaxOutpoints && effective.MaxBytes == previous.limits.MaxBytes && effective.MaxDepth > previous.limits.MaxDepth) ||
			(effective == previous.limits && key < previous.key)
		if prefer {
			selected[origin] = selectedLimits{limits: effective, key: key}
		}
	}
	for _, origin := range snap.Origins() {
		merge(origin, sitesfile.Entry{Kind: "origin", Value: origin})
	}
	for _, domain := range snap.Domains() {
		merge(domainOrigins[domain], sitesfile.Entry{Kind: "domain", Value: domain})
	}
	result := make(map[string]ScopeLimits, len(selected))
	for origin, choice := range selected {
		result[origin] = choice.limits
	}
	return result
}

// PinConflict reports whether entry's selector disagrees with another
// cached, currently-resolved entry for the same origin. It deliberately
// consults only the TXT cache: an admin list operation must never query DNS.
func (p *Policy) PinConflict(ctx context.Context, entry sitesfile.Entry) bool {
	if entry.Pin.Kind == "" || ctx.Err() != nil {
		return false
	}
	snap := p.sites.Snapshot()
	type candidate struct {
		entry  sitesfile.Entry
		origin string
	}
	candidates := make([]candidate, 0)
	for _, origin := range snap.Origins() {
		if pin := snap.OriginPin(origin); pin.Kind != "" {
			candidates = append(candidates, candidate{sitesfile.Entry{Kind: "origin", Value: origin, Pin: pin}, origin})
		}
	}
	for _, domain := range snap.Domains() {
		pin := snap.DomainPin(domain)
		if pin.Kind == "" {
			continue
		}
		if origin, ok := p.txt.LookupCached(ctx, domain); ok {
			candidates = append(candidates, candidate{sitesfile.Entry{Kind: "domain", Value: domain, Pin: pin}, origin})
		}
	}
	for _, current := range candidates {
		if current.entry.Kind != entry.Kind || current.entry.Value != entry.Value || current.entry.Pin != entry.Pin {
			continue
		}
		for _, other := range candidates {
			if other.origin == current.origin && other.entry.Pin != current.entry.Pin {
				return true
			}
		}
	}
	return false
}

// Domains returns the snapshot's "domain" entries, sorted.
func (s *Snapshot) Domains() []string {
	if s == nil {
		return nil
	}
	return sortedSet(s.domains)
}

func sortedSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TrackedOrigins returns the origins the policy allows, the set whose
// versions the node tracks: each "origin" entry, then the origin each
// "domain" entry's TXT record names, in sorted order, without repeats and
// at most limit of them. A domain whose TXT record names no origin is left
// out until it does. Its lookups go through the resolver and its cache,
// exactly as a request for that domain's site would.
func (p *Policy) TrackedOrigins(ctx context.Context, limit int) []string {
	if limit <= 0 {
		return nil
	}
	snap := p.sites.Snapshot()
	seen := make(map[string]bool)
	var out []string
	add := func(origin string) (full bool) {
		if !seen[origin] {
			seen[origin] = true
			out = append(out, origin)
		}
		return len(out) >= limit
	}
	for _, origin := range snap.Origins() {
		if add(origin) {
			return out
		}
	}
	for _, domain := range snap.Domains() {
		if ctx.Err() != nil {
			break
		}
		if origin, ok := p.txt.Lookup(ctx, domain, false); ok && add(origin) {
			break
		}
	}
	return out
}
