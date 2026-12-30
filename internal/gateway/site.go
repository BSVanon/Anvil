package gateway

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/clientkey"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/errclass"
)

// originHeader/outpointHeader identify the served origin and outpoint. A HEAD
// request against a public ordinals gateway
// (https://ordinals.gorillapool.io/content/<origin>?seq=-1, checked
// 2026-11-20) returned only standard/CDN headers — date, content-type,
// content-length, server, x-powered-by, vary, cache-control, etag,
// cf-cache-status, report-to, nel, cf-ray — no origin or outpoint header
// of its own to reuse, so this uses these names.
const (
	originHeader   = "X-Origin"
	outpointHeader = "X-Outpoint"
)

// SiteHandlerConfig constructs a SiteHandler.
type SiteHandlerConfig struct {
	Policy *Policy
	// Content must be the node's existing content server
	// (srv.ContentServer(), internal/api's hook) so sites are served from
	// the same warm cache /content/ already uses.
	Content          contentFetcher
	Versions         Versions // nil defaults to DefaultVersions{}
	RootMaxAge       time.Duration
	ContentScope     string // "site" (default) or "any"
	TrustProxy       bool
	TrustProxyHops   int
	Counters         *Counters // default a fresh, unshared Counters
	Logger           *slog.Logger
	RatePerSec       float64
	RateBurst        int
	ScopeScanTimeout time.Duration
	ScopeRetryTTL    time.Duration
	ScopeLimits      ScopeLimits
	RootExpander     RootExpander

	SiteConfig          bool
	SiteConfigInventory *Inventory
	SiteConfigEnabled   []string
}

// SiteHandler serves the latest version, site map paths (with site config when
// enabled), and "/content/<txid>_<vout>" on a publisher's domain. It enforces
// Policy, content scope and per-client rate limits, and returns a plain 404
// for a host that Policy refuses.
type SiteHandler struct {
	policy     *Policy
	content    contentFetcher
	versions   Versions
	scope      *scopeCache
	limiter    *limiter
	counters   *Counters
	logger     *slog.Logger
	rootMaxAge time.Duration
	scopeAny   bool
	trustProxy bool
	trustHops  int
	limits     ScopeLimits
	siteMaps   *siteMapCache

	siteConfigIssues    siteConfigIssues
	siteConfigs         *siteConfigCache
	siteConfigInventory *Inventory
	siteConfigEnabled   []string
}

// NewSiteHandler builds a SiteHandler from cfg.
func NewSiteHandler(cfg SiteHandlerConfig) *SiteHandler {
	versions := cfg.Versions
	if versions == nil {
		versions = DefaultVersions{}
	}
	if cfg.RootMaxAge <= 0 {
		cfg.RootMaxAge = 60 * time.Second
	}
	if cfg.Counters == nil {
		cfg.Counters = &Counters{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.RatePerSec <= 0 {
		cfg.RatePerSec = siteTrafficRate
	}
	if cfg.RateBurst <= 0 {
		cfg.RateBurst = siteTrafficBurst
	}
	scope := newScopeCacheWithOptions(cfg.Content, cfg.ScopeScanTimeout, cfg.ScopeRetryTTL)
	scope.limits = normalizeScopeLimits(cfg.ScopeLimits)
	scope.rootExpander = cfg.RootExpander
	scope.logger, scope.counters = cfg.Logger, cfg.Counters
	sh := &SiteHandler{
		policy:     cfg.Policy,
		content:    cfg.Content,
		versions:   versions,
		scope:      scope,
		limiter:    newLimiter(cfg.RatePerSec, cfg.RateBurst),
		counters:   cfg.Counters,
		logger:     cfg.Logger,
		rootMaxAge: cfg.RootMaxAge,
		scopeAny:   cfg.ContentScope == "any",
		trustProxy: cfg.TrustProxy,
		trustHops:  cfg.TrustProxyHops,
		limits:     scope.limits,
		siteMaps:   newSiteMapCache(cfg.Content),
	}
	if cfg.SiteConfig {
		sh.siteConfigs = newSiteConfigCache(cfg.Content)
		sh.siteConfigInventory = cfg.SiteConfigInventory
		sh.siteConfigEnabled = slices.Clone(cfg.SiteConfigEnabled)
	}
	sh.setVersionHistory(versions)
	return sh
}

// Stats returns the aggregate counters, ready for internal/api's
// SetGatewayStats hook.
func (sh *SiteHandler) Stats() map[string]int64 {
	return sh.counters.Snapshot()
}

// ServeHTTP implements http.Handler.
func (sh *SiteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Every site response, success or error, carries this.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	sh.counters.Requests.Add(1)

	host := normalizeHost(r.Host)
	origin, pin, limits, entry, ok := sh.policy.allowedSiteWithLimits(r.Context(), host, sh.limits)
	if !ok {
		sh.counters.NotFound.Add(1)
		http.NotFound(w, r)
		return
	}

	key := clientkey.Key(clientkey.IP(r, sh.trustProxy, sh.trustHops))
	if !sh.limiter.Allow(key) {
		setSiteCORS(w.Header(), false)
		mergeExposeHeaders(w.Header(), "Retry-After")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	switch {
	case r.URL.Path == "/" && r.URL.Query().Has("seq"):
		// A version is asked for as /content/<origin>?seq= (serveVersion).
		// "/" with a seq is not served, and must not fall through to "/"'s
		// plain latest-version behaviour below.
		setSiteCORS(w.Header(), false)
		sh.decorateSiteMapResponse(w, r, origin, NewPinnedVersions(sh.versions, origin, pin))
		sh.counters.NotFound.Add(1)
		http.NotFound(w, r)
	case r.URL.Path == "/":
		setSiteCORS(w.Header(), false)
		sh.serveSitePath(w, r, origin, NewPinnedVersions(sh.versions, origin, pin), entry)
	case strings.HasPrefix(r.URL.Path, "/content/"):
		setSiteCORS(w.Header(), false)
		sh.serveContentPath(w, r, origin, NewPinnedVersions(sh.versions, origin, pin), limits)
	default:
		sh.serveSitePath(w, r, origin, NewPinnedVersions(sh.versions, origin, pin), entry)
	}
}

// serveContentPath implements "/content/<txid>_<vout>", subject to the
// content scope.
//
// With ?seq, the outpoint is an origin, and the version of it that seq
// names is served instead.
func (sh *SiteHandler) serveContentPath(w http.ResponseWriter, r *http.Request, origin string, versions Versions, limits ScopeLimits) {
	target := strings.TrimPrefix(r.URL.Path, "/content/")
	locator, pathSeq, hasPathSeq, pathErr := content.SplitVersionLocator(target)
	if pathErr != nil || (hasPathSeq && r.URL.Query().Has("seq")) {
		http.Error(w, "invalid seq: want -1 or a version number", http.StatusBadRequest)
		return
	}
	seq := pathSeq
	versioned := hasPathSeq || r.URL.Query().Has("seq")
	if !hasPathSeq && r.URL.Query().Has("seq") {
		var err error
		seq, err = content.ParseVersionSequence(r.URL.Query().Get("seq"))
		if err != nil {
			http.Error(w, "invalid seq: want -1 or a version number", http.StatusBadRequest)
			return
		}
	}
	outpoint, ok := parseOutpoint(locator)
	if !ok {
		if match := outpointRe.FindStringSubmatch(locator); match != nil {
			if _, err := strconv.ParseUint(match[2], 10, 32); err != nil {
				http.Error(w, "invalid txid", http.StatusBadRequest)
				return
			}
		}
		sh.counters.NotFound.Add(1)
		http.NotFound(w, r)
		return
	}

	if !sh.scopeAny {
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
		// The site's own origin is always part of its scope, even when a
		// scanner has not fetched it yet. This also lets ?seq=-1 resolve via
		// the same pinned Versions wrapper as root serving.
		if outpoint != origin && !sh.scope.InScopeWithLimits(r.Context(), origin, latest, outpoint, limits) {
			sh.counters.ScopeRefused.Add(1)
			http.NotFound(w, r)
			return
		}
	}
	if versioned {
		sh.serveVersionWithVersions(w, r, outpoint, seq, versions)
		return
	}

	txid, vout, ok := splitOutpoint(outpoint)
	if !ok {
		sh.counters.NotFound.Add(1)
		http.NotFound(w, r)
		return
	}
	data, contentType, err := sh.content.Inscription(r.Context(), txid, vout)
	if err != nil {
		sh.logger.Warn("gateway content fetch failed", "error_class", errclass.ErrorClass(err))
		http.Error(w, "fetch failed", http.StatusBadGateway)
		return
	}

	w.Header().Set(originHeader, origin)
	w.Header().Set(outpointHeader, outpoint)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", content.ImmutableCacheControl)
	_, _ = w.Write(data)
}

// etagMatches reports whether header (an If-None-Match value, possibly a
// comma-separated list, or "*") matches etag.
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		if strings.TrimSpace(part) == etag {
			return true
		}
	}
	return false
}
