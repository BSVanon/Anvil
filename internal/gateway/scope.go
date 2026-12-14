package gateway

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"golang.org/x/sync/singleflight"
)

// scanScope's loop checks bytesFetched against the configured byte limit before
// each fetch, not against the next fetch's size — content.Inscription has
// no up-front, pre-fetch size signal to check against (its only per-fetch
// bound is internal/content/woc_limit.go's maxWoCTxHexBytes, 32 MiB of hex
// decoding to a 16 MiB transaction, applied inside the fetch itself, not
// exposed to callers beforehand) — so the scan can run up to one more
// fetch past that limit before the next loop check stops it: a 16 MiB
// single fetch is this scan's worst-case overshoot, making ~48 MiB at the
// default limit the worst-case transient memory
// one scan's fetches hold, on top of content.Server's own, separate
// inscription cache.

// scopeScanTimeout bounds the shared, singleflighted scan's own detached
// context. The scan runs independently of whichever caller happened
// to trigger it (see InScope), so this is now the only deadline it has,
// and it has to absorb a run of individually-slow-but-legitimate fetches
// without tripping, or every such scan would go uncached and re-run on
// every request. A single Inscription() fetch can itself legitimately
// take up to ~30s in the worst case — WhatsOnChain's hex endpoint and its
// JSON fallback can each take the content server's own 15s HTTP timeout
// (internal/content/serve.go's client field) before falling through — so
// 30s is this scan's per-fetch floor, not a sane scan-wide ceiling. Two
// minutes gives room for several such slow-but-legitimate fetches in a
// row while staying nowhere near the pathological worst case (up to
// the configured maximum number of sequential fetches against a consistently slow
// source would take hours, far past any caller still waiting on it), so
// a genuinely wedged or consistently slow source still can't hold the
// scan — and the singleflight group every other caller for the same key
// is waiting on — open indefinitely.
const scopeScanTimeout = 2 * time.Minute

// scopeIncompleteCacheTTL and scopeFailedFetchTTL bound retry behavior for
// amplification bound. Before this, an incomplete result was
// never cached at all, so a site that references one persistently
// failing outpoint paid for a full breadth-first rescan — up to
// scopeScanTimeout and the configured outpoint limit — on every single
// request; if the failure was a transient upstream 429, every one of
// those repeat scans' fetches fed back into the very rate limit causing
// it. Now: an incomplete result (a fetch error or the scan timing out) is
// cached too, just for this much shorter window, bounding the cost to at
// most one rescan per window rather than one per request. The specific
// outpoint that failed is also, separately, negatively cached for the
// same window, so a second site that happens to reference the very same
// broken outpoint doesn't pay for its own independent retry of it (see
// negativeCachingFetcher). Both default to the same value but are named
// separately since nothing requires them to always match.
const (
	scopeIncompleteCacheTTL = 60 * time.Second
	scopeFailedFetchTTL     = 60 * time.Second
)

// contentFetcher is the subset of *content.Server the scope scanner and
// SiteHandler need — narrow so tests can fake content without a real
// content.Server (which needs a live fetch source).
type contentFetcher interface {
	Inscription(ctx context.Context, txid string, vout int) (data []byte, contentType string, err error)
}

// scopeResult is one scan's reachable outpoint set. complete controls
// caching: true for a scan that ran to its natural end — exhausting
// its queue, or stopping at the deterministic outpoint, byte, or depth
// bounds, all of which are complete, correct
// answers by design — false for one cut short by its context (a timeout)
// or by a fetch error (the detached context means no caller's own
// cancellation can reach it any more, so those are the only two ways left
// to end up incomplete). expires is zero for a
// complete result (cached with no TTL, exactly as before); set to
// scopeIncompleteCacheTTL past when it was cached for an incomplete one,
// so a persistently failing reference is bounded to one rescan per
// window rather than one per request, while still eventually trying
// again rather than wedging a site's scope incomplete forever.
type scopeResult struct {
	origin         string
	set            map[string]struct{}
	complete       bool
	expires        time.Time
	truncatedBy    map[string]bool
	bytesFetched   int64
	limits         ScopeLimits
	follows        []scopeFollow
	followsChecked time.Time
}

// scopeCache caches the result per (origin, latest
// outpoint)" plus "one scan per site at a time", combined: singleflight
// already gives both — concurrent callers for the same key share one
// scan, and its result is memoized under that key. content wraps
// whatever was passed to newScopeCache in a negativeCachingFetcher (fix
// shared scan), so every scan sharing this scopeCache also shares one
// per-outpoint negative-fetch cache. now is overridable in tests, the
// same way Resolver's is.
type scopeCache struct {
	content      contentFetcher
	resolver     content.VersionResolver
	rootExpander RootExpander
	limits       ScopeLimits
	logger       *slog.Logger
	counters     *Counters
	sf           singleflight.Group
	now          func() time.Time
	// history, when set, lists an origin's versions; see versionRoots.
	history func(origin string) []string

	mu          sync.Mutex
	byKey       map[string]*scopeResult
	keyOf       map[string]map[string]struct{} // origin -> cached keys
	warned      map[string]struct{}            // cache keys already warned truncated
	counted     map[string]struct{}            // cache keys already counted truncated
	scanTimeout time.Duration
	retryTTL    time.Duration
}

func newScopeCache(content contentFetcher) *scopeCache {
	return newScopeCacheWithOptions(content, 0, 0)
}

func newScopeCacheWithOptions(content contentFetcher, scanTimeout, retryTTL time.Duration) *scopeCache {
	if scanTimeout <= 0 {
		scanTimeout = scopeScanTimeout
	}
	if retryTTL <= 0 {
		retryTTL = scopeIncompleteCacheTTL
	}
	sc := &scopeCache{
		byKey: make(map[string]*scopeResult), keyOf: make(map[string]map[string]struct{}),
		warned: make(map[string]struct{}), counted: make(map[string]struct{}),
		now: time.Now, limits: defaultScopeLimits, logger: slog.Default(), scanTimeout: scanTimeout, retryTTL: retryTTL,
	}
	sc.content = &negativeCachingFetcher{
		inner:  content,
		now:    func() time.Time { return sc.now() },
		failed: make(map[string]time.Time),
	}
	return sc
}

// InScope reports whether target (a txid_vout outpoint) is in origin's
// content scope, scanning and caching by (origin, latestOutpoint) if
// needed. origin and latestOutpoint are always themselves in
// scope: they are the scan's roots, not something reachability needs to
// prove.
//
// The shared, singleflighted scan runs under its own context, detached from
// whichever caller happens to trigger it (context.WithoutCancel) and
// bounded by its own timeout (scopeScanTimeout) rather than ctx's
// cancellation — so a caller disconnecting mid-scan can neither truncate
// the scan nor, by extension, ever poison the cache with a truncated
// result for every other caller sharing the same (origin, latestOutpoint)
// key. Every scopeResult (complete or not) is stored in byKey; cacheGet
// is what makes an incomplete one's residency temporary.
func (c *scopeCache) InScope(ctx context.Context, origin, latestOutpoint, target string) bool {
	return c.InScopeWithLimits(ctx, origin, latestOutpoint, target, c.limits)
}

func (c *scopeCache) InScopeWithLimits(ctx context.Context, origin, latestOutpoint, target string, limits ScopeLimits) bool {
	if target == origin || target == latestOutpoint {
		return true
	}
	result := c.scopeWithLimits(ctx, origin, latestOutpoint, limits)
	return result != nil && result.has(target)
}

// scope is InScope's cached, singleflighted scan, returning the whole
// result: the content index (scope_index.go) needs every outpoint in it,
// not one answer. Its scan, context and caching are exactly InScope's.
func (c *scopeCache) scope(ctx context.Context, origin, latestOutpoint string) *scopeResult {
	return c.scopeWithLimits(ctx, origin, latestOutpoint, c.limits)
}

func (c *scopeCache) scopeWithLimits(ctx context.Context, origin, latestOutpoint string, limits ScopeLimits) *scopeResult {
	limits = normalizeScopeLimits(limits)
	key := scopeCacheKey(origin, latestOutpoint, limits)
	if cached := c.cacheGet(key); cached != nil {
		return cached
	}
	v, _, _ := c.sf.Do(key, func() (interface{}, error) {
		if cached := c.cacheGet(key); cached != nil {
			return cached, nil
		}

		scanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.scanTimeout)
		defer cancel()
		versions, rooted := c.versionRoots(origin, latestOutpoint)
		result := scanScope(scanCtx, c.content, origin, latestOutpoint, limits, scopeScanOptions{resolver: c.resolver, rootExpander: c.rootExpander}, versions...)
		if len(result.follows) > 0 {
			result.followsChecked = c.now()
		}
		if !result.complete || !rooted {
			result.expires = c.now().Add(c.retryTTL)
		}

		c.mu.Lock()
		prefix := origin + "|" + latestOutpoint + "|"
		for previous := range c.keyOf[origin] {
			if !strings.HasPrefix(previous, prefix) {
				c.removeKeyLocked(origin, previous)
			}
		}
		if _, replaced := c.byKey[key]; replaced {
			c.removeKeyLocked(origin, key)
		}
		if c.keyOf[origin] == nil {
			c.keyOf[origin] = make(map[string]struct{})
		}
		c.keyOf[origin][key] = struct{}{}
		c.byKey[key] = result
		_, warned := c.warned[key]
		_, counted := c.counted[key]
		truncated := len(result.truncatedBy) > 0
		logger, counters := c.logger, c.counters
		if truncated {
			if !warned {
				c.warned[key] = struct{}{}
			}
			if counters != nil && !counted {
				c.counted[key] = struct{}{}
			}
		}
		c.mu.Unlock()
		if truncated && !warned {
			logTruncation(logger, nil, origin, result)
		}
		if truncated && counters != nil && !counted {
			counters.ScopeTruncated.Add(1)
		}
		return result, nil
	})
	result, _ := v.(*scopeResult)
	return result
}

// cacheGet returns key's cached result if present and not expired. A
// complete result's expires is the zero Time, which is never "after" c's
// current time, so it never expires;
// an incomplete result's non-zero expires does, once c.now() passes it —
// cacheGet then returns nil, same as a plain cache miss, letting InScope
// rescan.
func (c *scopeCache) cacheGet(key string) *scopeResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached, ok := c.byKey[key]
	if !ok {
		return nil
	}
	if !cached.expires.IsZero() && c.now().After(cached.expires) {
		return nil
	}
	if !c.followsCurrent(cached, c.now()) {
		c.removeKeyLocked(key[:strings.IndexByte(key, '|')], key)
		return nil
	}
	return cached
}

// scanScope performs a breadth-first reachability scan from
// origin and latestOutpoint, bounded by depth, outpoint count and bytes
// fetched. Hitting any of those deterministic bounds simply stops
// expansion — everything found up to that point is a complete, correct
// (if conservative) scope, fit to cache. Stopping because ctx is
// done (the scan's own bounded timeout — see InScope) is different:
// expansion is abandoned early, so the queue may still have held
// references this run never got to discover — the returned set is still
// the best answer available for the caller waiting on it right now, but
// it is marked incomplete, and InScope never caches an incomplete result.
// A per-node fetch error also marks the result incomplete (for the same
// caching reason) but does NOT stop the scan early: that node stays in
// scope (it WAS referenced), it just can't be scanned further for its own
// references, exactly as before — only the final caching decision changes.
//
// versions are further roots: the origin's other versions, newest first. They
// are queued only after the origin and latestOutpoint frontier has drained.
func scanScope(ctx context.Context, fetcher contentFetcher, origin, latestOutpoint string, limits ScopeLimits, options scopeScanOptions, versions ...string) *scopeResult {
	limits = normalizeScopeLimits(limits)
	visited, rootSet := admitScopeRoots(origin, latestOutpoint, limits, len(versions))
	truncated := make(map[string]bool)
	var queue []frontierNode
	queued := map[string]struct{}{}
	queueRoots := func(roots []string) {
		for _, root := range roots {
			if _, seen := queued[root]; seen {
				continue
			}
			queued[root] = struct{}{}
			queue = append(queue, frontierNode{root, 0})
		}
	}
	queueRoots([]string{origin, latestOutpoint})
	bytesFetched := int64(0)
	complete := true
	var follows []scopeFollow
	add := func(outpoint string, depth int) bool {
		if _, seen := visited[outpoint]; seen {
			return true
		}
		if len(visited) >= limits.MaxOutpoints {
			truncated["outpoints"] = true
			return false
		}
		visited[outpoint] = struct{}{}
		queue = append(queue, frontierNode{outpoint: outpoint, depth: depth})
		return true
	}
	for {
		for len(queue) > 0 && !outpointLimitStops(queue, len(visited), limits.MaxOutpoints, origin, latestOutpoint, truncated) {
			if err := ctx.Err(); err != nil {
				complete = false
				break
			}
			if bytesFetched >= limits.MaxBytes {
				truncated["bytes"] = true
				break
			}
			node := queue[0]
			queue = queue[1:]
			if node.depth >= limits.MaxDepth {
				truncated["depth"] = true
				continue
			}
			txid, vout, ok := splitOutpoint(node.outpoint)
			if !ok {
				continue
			}
			data, contentType, err := fetcher.Inscription(ctx, txid, vout)
			if err != nil {
				complete = false
				continue
			}
			bytesFetched += int64(len(data))
			if options.rootExpander != nil {
				if _, root := rootSet[node.outpoint]; root {
					for _, raw := range options.rootExpander(contentType, data) {
						if ref, valid := parseOutpoint(raw); valid {
							add(ref, 1)
						}
					}
				}
			}
			if !isScannableText(contentType) {
				continue
			}
			for _, match := range scopeRefRe.FindAllStringSubmatch(string(data), -1) {
				ref, valid := parseOutpoint(match[1] + "_" + match[2])
				if !valid {
					continue
				}
				if !add(ref, node.depth+1) {
					break
				}
				seq, versioned := followSequence(match)
				if !versioned {
					continue
				}
				follow, tracked, err := resolveScopeFollow(options.resolver, ref, seq)
				if err != nil {
					complete = false
					continue
				}
				if tracked {
					follows = append(follows, follow)
					if !add(follow.content, node.depth+1) {
						break
					}
				}
			}
		}
		if len(queue) > 0 || len(versions) == 0 {
			break
		}
		if ctx.Err() != nil {
			complete = false
			break
		}
		if bytesFetched >= limits.MaxBytes {
			truncated["bytes"] = true
			break
		}
		admitted := admitVersionRoots(visited, rootSet, limits, versions, truncated)
		versions = nil
		queued = make(map[string]struct{}, len(admitted))
		queueRoots(admitted)
	}
	return &scopeResult{
		origin: origin, set: visited, complete: complete, truncatedBy: truncated, bytesFetched: bytesFetched,
		limits: limits, follows: follows,
	}
}
