package main

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/gateway"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/ordtrack"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// gatewayReloadInterval is how often the sites file's mtime is checked
// for a hot reload — the same shape as main's existing periodic-ticker
// goroutines (e.g. gossip's demand decay), just on its own interval.
const gatewayReloadInterval = 5 * time.Second

// wireGateway returns the handler main's API listener goroutine serves,
// once it has started version tracking where the node tracks versions
// (wireTracking, given deps) and installed [content] serve
// (wireContentServe): gatewayHandler's, with that tracker, the content
// index and the mesh manager in deps.
func wireGateway(cfg *config.Config, srv *api.Server, logger *slog.Logger, deps trackingDeps, runtimes ...*nodeRuntime) http.Handler {
	handler, start := prepareGateway(cfg, srv, logger, deps, runtimes...)
	start()
	return handler
}

func prepareGateway(cfg *config.Config, srv *api.Server, logger *slog.Logger, deps trackingDeps, runtimes ...*nodeRuntime) (http.Handler, func()) {
	tracker := wireTracking(cfg, srv, logger, deps)
	index := wireContentServe(context.Background(), cfg, srv, logger, tracker)
	ctx := context.Background()
	if len(runtimes) == 0 {
		return prepareGatewayHandler(ctx, cfg, srv, logger, tracker, index, deps.gossip, nil)
	}
	rt := runtimes[0]
	rt.wireWatch(tracker)
	if cfg.Gateway.Enabled && cfg.Gateway.IPTLS == "acme" {
		ctx, rt.cancelGateway = context.WithCancel(ctx)
	}
	return prepareGatewayHandler(ctx, cfg, srv, logger, tracker, index, deps.gossip, rt.registerHTTPServer,
		func(manager *gateway.IPCertManager) { rt.gatewayIPCerts = manager })
}

// gatewayHandler: with [gateway] off (the default), this is exactly
// srv.Handler() — no Router is even constructed, the sites file is
// never read, and startGatewayTLS is never called, so a standard node's
// behaviour stays byte-for-byte what it is today, and nothing listens on
// 80 or 443.
//
// With [gateway] on, it builds the gateway mechanism (internal/gateway's
// Allowlist, Resolver, Policy and SiteHandler) over the node's existing
// content cache and API, wires the gateway counters into the existing
// GET /stats, starts the sites file's hot-reload ticker, starts the
// TLS/plain listeners (gossipMgr may be nil — see startGatewayTLS), and
// returns a Router that sends requests for the configured API host and IPs
// to the API and every allowed site to the SiteHandler. startGatewayTLS
// makes a shallow copy for 443 and adds /mesh for the gateway identity
// there. A non-nil tracker serves the sites' versions and, until ctx ends, tracks
// every origin the policy allows; a non-nil index (a scoped node's, from
// wireContentServe) covers them too, so the API host serves their scope.
// [content] serve never changes what a site host serves.
func gatewayHandler(ctx context.Context, cfg *config.Config, srv *api.Server, logger *slog.Logger, tracker *ordtrack.Tracker, index *gateway.ScopeIndex, gossipMgr *anvilgossip.Manager) http.Handler {
	return gatewayHandlerRegistered(ctx, cfg, srv, logger, tracker, index, gossipMgr, nil)
}

func gatewayHandlerRegistered(ctx context.Context, cfg *config.Config, srv *api.Server, logger *slog.Logger, tracker *ordtrack.Tracker, index *gateway.ScopeIndex, gossipMgr *anvilgossip.Manager, registerServer func(*http.Server), trackIPCerts ...func(*gateway.IPCertManager)) http.Handler {
	handler, start := prepareGatewayHandler(ctx, cfg, srv, logger, tracker, index, gossipMgr, registerServer, trackIPCerts...)
	start()
	return handler
}

func prepareGatewayHandler(ctx context.Context, cfg *config.Config, srv *api.Server, logger *slog.Logger, tracker *ordtrack.Tracker, index *gateway.ScopeIndex, gossipMgr *anvilgossip.Manager, registerServer func(*http.Server), trackIPCerts ...func(*gateway.IPCertManager)) (http.Handler, func()) {
	if !cfg.Gateway.Enabled {
		return srv.Handler(), func() {}
	}

	// One Counters shared between the Resolver and the SiteHandler: the
	// TXT-lookup counters (gateway_txt_lookups, gateway_txt_stale_served)
	// are incremented inside the Resolver, but the SiteHandler serves all
	// of these counters from its own Stats() via SetGatewayStats below —
	// so both must increment the same instance.
	counters := &gateway.Counters{}

	allow := gateway.NewAllowlistWithSources(
		cfg.Gateway.SitesFile,
		gateway.OperatorSitesFile(cfg.Node.DataDir),
		gateway.RegistrationFile(cfg.Node.DataDir),
		cfg.Gateway.APIHost,
		logger,
	)
	bootSites := allow.Snapshot()
	srv.SetGatewayRegistrationReload(allow.Reload)
	resolver := gateway.NewResolver(gatewayResolverOptions(cfg.Gateway, counters))
	policy := gateway.NewPolicy(allow, resolver)
	limitsPath := gateway.SiteLimitsFile(cfg.Node.DataDir)
	reloadSiteLimits := func() {
		limits, err := gateway.ReadSiteLimits(limitsPath)
		if err != nil {
			warnStartupError(logger, "gateway site limits file invalid, keeping last good limits", err)
		} else {
			policy.SetSiteLimits(limits)
		}
	}
	reloadSiteLimits()
	reloadSites := func() {
		reloadSiteLimits()
		allow.Reload()
	}
	srv.SetAdminSiteReload(reloadSites)
	var versions gateway.Versions
	if tracker != nil {
		versions = tracker
	}
	srv.SetAdminSitePinStatus(gatewayPinStatus(policy, resolver, versions))

	// The API host's current-version route shares the live pin view used to
	// withdraw and rebuild scoped publication. Explicit sequences remain raw.
	var versionView *gateway.PinnedVersionView
	if tracker != nil {
		versionView = gateway.NewPinnedVersionView(tracker)
		srv.ContentServer().SetVersions(versionView, time.Duration(cfg.Gateway.RootMaxAge)*time.Second)
	}

	// Sites serve their versions from the tracker, which tracks every
	// origin the policy allows, as the content index of a scoped node
	// covers them.
	if tracker != nil || index != nil {
		f := &policyFollower{set: followSet(tracker, index, cfg.Content.AllowOrigins, func() []string { return watchedOrigins(cfg.Ops) }), allow: allow, policy: policy, versions: versionView, configured: cfg.Content.TrackOrigins, max: cfg.Content.MaxTrackedOrigins, kick: make(chan struct{}, 1),
			baseLimits: gateway.ScopeLimits{MaxDepth: cfg.Gateway.ScopeMaxDepth, MaxOutpoints: cfg.Gateway.ScopeMaxOutpoints, MaxBytes: cfg.Gateway.ScopeMaxBytes}}
		if index != nil {
			f.pins = index.SetPins
			f.limits = index.SetLimits
		}
		f.reload(allow.Snapshot())
		allow.SetReloadHook(f.reload)
		go f.run(ctx, gatewayReloadInterval)
	}

	// content_scope = "any" overrides [content] serve for every site this
	// sites file names; warn once at startup (doctorGatewayChecksWithAPI
	// gives the detailed warning in `anvil doctor` under the same condition).
	entries, err := sitesfile.Read(cfg.Gateway.SitesFile)
	if err == nil {
		if contentScopeAnyWarning(cfg.Content.Serve, cfg.Gateway.ContentScope, entries) != "" {
			logger.Warn(`[content] serve is narrowed, but [gateway] content_scope="any" still serves any outpoint on configured sites`, "sites", len(entries))
		}
	}

	inventory := gateway.LoadOrCreateInventoryFromSnapshot(filepath.Join(cfg.Node.DataDir, "gateway", "site_config_inventory.json"), bootSites)
	sites := gateway.NewSiteHandler(gateway.SiteHandlerConfig{
		Policy:              policy,
		Content:             srv.ContentServer(),
		Versions:            versions,
		RootMaxAge:          time.Duration(cfg.Gateway.RootMaxAge) * time.Second,
		ContentScope:        cfg.Gateway.ContentScope,
		TrustProxy:          cfg.API.TrustProxy,
		TrustProxyHops:      cfg.API.TrustProxyHops,
		Counters:            counters,
		Logger:              logger,
		RatePerSec:          cfg.Gateway.SiteRatePerSec,
		RateBurst:           cfg.Gateway.SiteRateBurst,
		ScopeScanTimeout:    cfg.Gateway.ScopeScanTimeoutDuration(),
		ScopeRetryTTL:       cfg.Gateway.ScopeRetryTTLDuration(),
		ScopeLimits:         gateway.ScopeLimits{MaxDepth: cfg.Gateway.ScopeMaxDepth, MaxOutpoints: cfg.Gateway.ScopeMaxOutpoints, MaxBytes: cfg.Gateway.ScopeMaxBytes},
		RootExpander:        gateway.SiteMapRootExpander,
		SiteConfig:          cfg.Gateway.SiteConfig == "on",
		SiteConfigInventory: inventory,
		SiteConfigEnabled:   cfg.Gateway.SiteConfigSites,
	})
	if index != nil {
		index.SetScopeObservability(counters, logger)
	}
	srv.SetAdminScopeTruncations(func() []gateway.ScopeTruncation {
		truncated := sites.ScopeTruncations()
		if index != nil {
			truncated = append(truncated, index.ScopeTruncations()...)
		}
		seen := make(map[string]bool)
		unique := truncated[:0]
		for _, item := range truncated {
			key := item.Origin + "\x00" + item.Limit
			if !seen[key] {
				seen[key] = true
				unique = append(unique, item)
			}
		}
		return unique
	})
	srv.SetGatewayStats(sites.Stats)
	srv.SetGatewayScopeReporter(sites)

	go func() {
		ticker := time.NewTicker(gatewayReloadInterval)
		defer ticker.Stop()
		for range ticker.C {
			reloadSites()
		}
	}()

	router := &gateway.Router{
		API:          srv.Handler(),
		Sites:        sites,
		APIHost:      cfg.Gateway.APIHost,
		APIIPs:       gateway.NewAPIIPSet(cfg.Gateway.APIIPs),
		IsolatedHost: cfg.Content.IsolatedHost,
	}
	ipCerts := gatewayIPCertManager(cfg, logger)
	cache, start := prepareGatewayTLS(ctx, cfg, policy, router, counters, gossipMgr, logger, ipCerts, registerServer)
	if len(trackIPCerts) > 0 {
		trackIPCerts[0](ipCerts)
	}
	srv.SetAdminDoctorSources(
		func() []string { return allow.Snapshot().Domains() },
		func(ctx context.Context, host string) doctor.CertificateState {
			state := cache.SiteCertState(ctx, host)
			return doctor.CertificateState{Present: state.Present, NotAfter: state.NotAfter, LastError: state.LastError}
		},
		func(ctx context.Context, host string) bool {
			_, ok := resolver.Lookup(ctx, host, false)
			return ok
		},
	)
	return router, start
}

func gatewayPinStatus(policy *gateway.Policy, resolver *gateway.Resolver, versions gateway.Versions) func(context.Context, sitesfile.Entry) (string, string) {
	return func(ctx context.Context, entry sitesfile.Entry) (string, string) {
		if entry.Pin.Kind == "" {
			return "", "unresolved"
		}
		ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		if policy.PinConflict(ctx, entry) {
			return "", "conflict"
		}
		if versions == nil {
			return "", "unresolved"
		}
		origin := entry.Value
		if entry.Kind == "domain" {
			var ok bool
			origin, ok = resolver.LookupCached(ctx, entry.Value)
			if !ok {
				return "", "unresolved"
			}
		}
		resolved, err := gateway.NewPinnedVersions(versions, origin, entry.Pin).ResolveVersionAt(origin, -1)
		if err != nil {
			return "", "unavailable"
		}
		return resolved.Outpoint, "resolved"
	}
}

func gatewayResolverOptions(cfg config.GatewayConfig, counters *gateway.Counters) gateway.ResolverConfig {
	return gateway.ResolverConfig{
		PositiveTTL: time.Duration(cfg.TXTCacheTTL) * time.Second, NegativeTTL: cfg.TXTNegativeTTLDuration(),
		StaleGrace: time.Duration(cfg.TXTStaleGrace) * time.Second, LookupTimeout: cfg.TXTLookupTimeoutDuration(),
		CacheEntries: cfg.TXTCacheEntries, RatePerSec: cfg.TXTRatePerSec, RateBurst: cfg.TXTRateBurst, Stats: counters,
	}
}
