package main

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/peerhygiene"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	goSdkOverlay "github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func warnUnadvertisableHostingURL(logger *slog.Logger, hostingURL string) {
	if logger != nil && !utils.IsAdvertisableURI(hostingURL) {
		logger.Warn(federation.HostingURLNotAdvertisableMessage)
	}
}

// overlayNetworkFromBSV returns the canonical overlay network identifier
// used by go-sdk's LookupResolver. Anvil runs on mainnet by default.
// (No testnet config field exists today; we'll add an override when
// testnet operators surface, but the BRC-100 ecosystem is mainnet-only
// in production so this hardcoded default is the right starting point.)
func overlayNetworkFromBSV(_ *config.Config) goSdkOverlay.Network {
	return goSdkOverlay.NetworkMainnet
}

// buildSyncConfiguration constructs the per-topic GASP policy map
// passed to the v3 engine. Every topic the engine currently hosts gets
// SyncConfigurationSHIP so the engine discovers peers via SLAP at sync
// time. tm_ship / tm_slap themselves use SyncConfigurationPeers seeded
// with the bootstrap SHIPTrackers / SLAPTrackers — the engine merges
// those into the peer set at NewEngine time but we set them again here
// so the post-construction upgrade path lands the same shape.
//
// When namedPeers is non-empty ([overlay] named_peers, closed-network
// mode), Anvil owns the authenticated sync loop. The engine retains one
// empty SyncConfigurationPeers entry per topic so it cannot also contact a
// named peer or perform public SHIP discovery.
//
// ListTopicManagers returns map[topicName]*MetaData; we iterate over
// the keys to enumerate registered topic names.
func buildSyncConfiguration(eng *engine.Engine, namedPeers []string) map[string]engine.SyncConfiguration {
	out := map[string]engine.SyncConfiguration{}
	for name := range eng.ListTopicManagers() {
		switch {
		case len(namedPeers) > 0:
			out[name] = engine.SyncConfiguration{Type: engine.SyncConfigurationPeers}
		case name == "tm_ship":
			out[name] = engine.SyncConfiguration{Type: engine.SyncConfigurationPeers, Peers: eng.SHIPTrackers}
		case name == "tm_slap":
			out[name] = engine.SyncConfiguration{Type: engine.SyncConfigurationPeers, Peers: eng.SLAPTrackers}
		default:
			out[name] = engine.SyncConfiguration{Type: engine.SyncConfigurationSHIP}
		}
	}
	return out
}

// resolveFederationTrackers decides the SHIPTrackers/SLAPTrackers pair
// wireV3Federation wires into the engine. When namedPeers ([overlay]
// named_peers) is non-empty, it is the sole source of truth: no
// ship_trackers/slap_trackers merge, no DEFAULT_SLAP_TRACKERS fallback —
// every outbound overlay call this wiring enables targets only these
// peers. Otherwise, behaviour is exactly what it was before this setting
// existed: configured ship_trackers/slap_trackers, falling back to
// go-sdk's DEFAULT_SLAP_TRACKERS (overlay-us-1.bsvb.tech,
// overlay-eu-1.bsvb.tech, overlay-ap-1.bsvb.tech, users.bapp.dev) when
// either is left blank.
func resolveFederationTrackers(cfg *config.Config, namedPeers []string) (shipTrackers, slapTrackers []string) {
	if len(namedPeers) > 0 {
		return namedPeers, namedPeers
	}
	slapTrackers = cfg.Overlay.SLAPTrackers
	if len(slapTrackers) == 0 {
		slapTrackers = append(slapTrackers, lookup.DEFAULT_SLAP_TRACKERS...)
	}
	shipTrackers = cfg.Overlay.SHIPTrackers
	if len(shipTrackers) == 0 {
		shipTrackers = append(shipTrackers, lookup.DEFAULT_SLAP_TRACKERS...)
	}
	return shipTrackers, slapTrackers
}

// sanitizeNamedPeers trims whitespace, canonicalizes URL scheme and host,
// drops trailing slashes and blanks, and returns each peer once.
// [overlay] named_peers, mirroring how [mesh] allowed_peers is sanitized
// (internal/gossip/allowlist.go's newPeerAllowlist) — so a stray blank
// string in the TOML list is never treated as "named_peers is set" and
// never reaches an HTTP call as a literal peer URL.
func sanitizeNamedPeers(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if parsed, err := url.Parse(p); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			parsed.Scheme = strings.ToLower(parsed.Scheme)
			parsed.Host = strings.ToLower(parsed.Host)
			parsed.Path = strings.TrimRight(parsed.Path, "/")
			p = parsed.String()
		} else {
			p = strings.TrimRight(p, "/")
		}
		if _, duplicate := seen[p]; duplicate {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// wireV3Federation wires the v3 engine's canonical BRC-88 federation
// surface (LookupResolver, SHIP/SLAP trackers, GASP SyncConfiguration)
// and starts its periodic sync loop. Called once nodeWallet exists — the
// caller must only call this when nodeWallet != nil.
//
// Gating:
//   - cfg.Overlay.EnableGASPSync must be true, or this is a no-op (GASP
//     routes still serve inbound requests).
//   - With [overlay] named_peers empty, behaviour is exactly as before
//     this setting existed: wiring additionally requires [node]
//     public_url to be set (adverts need it; see
//     internal/overlay/federation/advertiser.go FindAllAdvertisements),
//     and the SHIP/SLAP Advertiser is constructed and its periodic
//     SyncAdvertisements loop started.
//   - With named_peers non-empty (closed network), GASP sync wiring
//     (LookupResolver, SHIP/SLAP trackers, SyncConfiguration,
//     runGASPSync) happens regardless of public_url — the "peer only
//     with named nodes, advertise nothing" case this setting exists for
//     needs GASP catch-up with no public_url at all. The Advertiser is
//     NEVER constructed in this mode, even when public_url is also set:
//     an advert transaction submitted via engine.Submit reaches
//     engine.Broadcaster/ARC unconditionally (main.go wires Broadcaster
//     regardless of named_peers), which would broadcast it to the public
//     Bitcoin network and permanently link this node's identity key and
//     HostingURL on-chain — the exact outcome closed-network mode exists
//     to prevent. This is logged once at startup.
//
// [overlay] named_peers, when wiring proceeds: every outbound overlay
// call this wiring enables — GASP sync for every topic, lookup
// federation, submit propagation to interested hosts, and SHIP/SLAP
// resolution — targets only the named peers. ship_trackers /
// slap_trackers and the DEFAULT_SLAP_TRACKERS fallback are not
// consulted; named_peers is the sole source of truth for
// SHIPTrackers/SLAPTrackers in that mode, so the node never contacts a
// baked-in Anvil endpoint or a public tracker.
//
// Returns a cancel func that stops whatever background loop(s) this call
// started (runSyncAdvertisements and/or runGASPSync, both previously on
// context.Background(), which no caller could ever stop). Always safe to
// call, including on every early return above, where it is a no-op — so
// a caller can unconditionally do defer wireV3Federation(...)() without
// checking which path was taken.
func wireV3Federation(
	cfg *config.Config,
	v3Eng *engine.Engine,
	gaspTracker *gaspstatus.Tracker,
	shipStore *federation.SHIPStorage,
	slapStore *federation.SLAPStorage,
	anvilStore *anvilstorage.Storage,
	nodeWallet sdkwallet.Interface,
	logger *slog.Logger,
	states ...*goodneighbour.State,
) func() {
	stop, _, start := wireV3FederationMint(cfg, v3Eng, gaspTracker, shipStore, slapStore, anvilStore, nodeWallet, nil, logger, states...)
	if start != nil {
		start(gaspDiscoveryPolicy{scope: cfg.Overlay.GASPPeers})
	}
	return stop
}

// wireV3FederationMintWithRetention wires the advertisement loops after
// declared topics have loaded. The caller starts GASP after startup wiring.
func wireV3FederationMintWithRetention(
	retentionBoot *error,
	cfg *config.Config,
	v3Eng *engine.Engine,
	gaspTracker *gaspstatus.Tracker,
	shipStore *federation.SHIPStorage,
	slapStore *federation.SLAPStorage,
	anvilStore *anvilstorage.Storage,
	nodeWallet sdkwallet.Interface,
	mintSrc *mintSources,
	logger *slog.Logger,
	states ...*goodneighbour.State,
) (func(), *advertMintGate, func(gaspDiscoveryPolicy)) {
	noop := func() {}
	if v3Eng == nil {
		return noop, nil, nil
	}
	if !cfg.Overlay.EnableGASPSync {
		log.Printf("v3 federation disabled (cfg.Overlay.EnableGASPSync = false); GASP routes still serve inbound requests")
		return noop, nil, nil
	}

	namedPeers := sanitizeNamedPeers(cfg.Overlay.NamedPeers)
	closedNetwork := len(namedPeers) > 0
	if !closedNetwork && cfg.Node.PublicURL == "" {
		return noop, nil, nil
	}

	shipTrackers, slapTrackers := resolveFederationTrackers(cfg, namedPeers)
	publicationTrackers := publicationDeliveryTrackers(cfg)

	// peerhygiene.NewResolver mirrors engine.NewLookupResolverWithNetwork
	// but routes every per-host lookup through a hygiene Facilitator, so
	// dead SLAP/SHIP peers get skipped/backed-off instead of re-queried on
	// every GASP sync + lookup resolution.
	resolver := peerhygiene.NewResolver(overlayNetworkFromBSV(cfg), slapTrackers, logger)
	v3Eng.LookupResolver = resolver
	v3Eng.SHIPTrackers = shipTrackers
	v3Eng.SLAPTrackers = slapTrackers
	v3Eng.SyncConfiguration = buildSyncConfiguration(v3Eng, namedPeers)

	ctx, cancel := context.WithCancel(context.Background())
	var mint *advertMintGate

	if !federationPublicationEnabled(cfg, v3Eng != nil, closedNetwork) {
		log.Printf("v3 federation: SHIP/SLAP advertiser disabled")
	} else if len(cfg.Overlay.PublishTopics) > 0 {
		raw := federation.NewAdvertiser(nodeWallet, cfg.Node.PublicURL, shipStore, slapStore, anvilStore)
		warnUnadvertisableHostingURL(logger, cfg.Node.PublicURL)
		var chosenState *goodneighbour.State
		if len(states) > 0 {
			chosenState = states[0]
		}
		mint = newAdvertMintGate(cfg.Node.DataDir, advertiseInterval(cfg.Overlay.AdvertiseIntervalSecs), mintSrc, logger)
		plan, missing := planPublishedTopics(v3Eng, cfg.Overlay.PublishTopics)
		adv := retainDeclaredAdverts(limitChosenAdvertiser(raw, chosenState, mint), cfg.Node.DataDir, plan.wants, retentionBoot, hostedAdvertNames(v3Eng))
		if !closedNetwork && !cfg.Mesh.Unlisted {
			// Upstream uses Advertiser as the gate for ordinary submit
			// propagation and for parsing SHIP peer-discovery records.
			v3Eng.Advertiser = adv
		}
		for _, name := range missing {
			logger.Warn("published topic is not hosted and will not be advertised", "name", name)
		}
		logger.Info("selected topics will be published on-chain under the node identity key", "topics", cfg.Overlay.PublishTopics, "public_url", cfg.Node.PublicURL)
		ledger, err := publication.Open(cfg.Node.DataDir, logger, time.Now)
		if err != nil {
			logger.Error("selected advertisement delivery ledger unavailable", "error", err)
		} else {
			go runChosenSyncAdvertisements(ctx, v3Eng, adv, plan, publicationTrackers, ledger, logger, cfg.Overlay.AdvertiseIntervalSecs, newChosenMintGate(chosenState, logger, mint))
		}
	} else {
		adv := federation.NewAdvertiser(nodeWallet, cfg.Node.PublicURL, shipStore, slapStore, anvilStore)
		warnUnadvertisableHostingURL(logger, cfg.Node.PublicURL)
		var state *goodneighbour.State
		if len(states) > 0 {
			state = states[0]
		}
		mint = newAdvertMintGate(cfg.Node.DataDir, advertiseInterval(cfg.Overlay.AdvertiseIntervalSecs), mintSrc, logger)
		v3Eng.Advertiser = retainDeclaredAdverts(limitChosenAdvertiser(adv, state, mint), cfg.Node.DataDir, hostedAdvertNames(v3Eng), retentionBoot)
		go runSyncAdvertisements(ctx, v3Eng, logger, cfg.Overlay.AdvertiseIntervalSecs, state)
	}

	log.Printf("v3 federation wired: %d topics syncable via canonical SHIP/SLAP (trackers=%d)",
		len(v3Eng.SyncConfiguration), len(slapTrackers))

	if gaspTracker != nil {
		gaspTracker.MarkEnabled()
	}
	gaspLimits := gaspGraphLimits{nodes: cfg.Overlay.GASPMaxGraphNodes, bytes: cfg.Overlay.GASPMaxGraphBytes}
	ctx = withGASPPeerRequestLimiter(ctx, newGASPPeerRequestLimiter(cfg.Overlay.GASPPeerRequestsPerSec))
	ctx = withGASPTopicQuotaGate(ctx, newGASPTopicQuotaGate(anvilStore, cfg.Overlay.TopicMaxBytes))
	if closedNetwork {
		if nodeWallet == nil {
			logger.Error("named-peer GASP sync requires the node identity wallet")
			return cancel, mint, nil
		}
		return cancel, mint, func(gaspDiscoveryPolicy) {
			go runNamedPeerGASPSyncWithTimeout(withGASPGraphLimits(ctx, gaspLimits), v3Eng, namedPeers, nodeWallet, logger, cfg.Overlay.GASPSyncIntervalSecs, cfg.Overlay.GASPSyncRunTimeoutSecs, cfg.Overlay.GASPSyncBackoffMaxSecs, gaspTracker)
		}
	}
	return cancel, mint, func(policy gaspDiscoveryPolicy) {
		if shipStore != nil && policy.shipHosts == nil {
			policy.shipHosts = shipStore.HostsForTopic
		}
		syncCtx := withGASPDiscoveryPolicy(withGASPGraphLimits(ctx, gaspLimits), policy)
		go runGASPSyncWithTimeout(syncCtx, v3Eng, logger, cfg.Overlay.GASPSyncIntervalSecs, cfg.Overlay.GASPSyncRunTimeoutSecs, cfg.Overlay.GASPSyncBackoffMaxSecs, gaspTracker)
	}
}

// runSyncAdvertisements ticks engine.SyncAdvertisements at the
// configured cadence. The canonical reconciliation loop creates
// missing SHIP/SLAP outputs for topics we host and revokes ones we no
// longer host. Runs once on boot then on a long cadence —
// advertisement state changes infrequently (operator topic config
// edits), so a tight loop would just churn the wallet. Default 1800s
// (30 min) preserved from v3.0.0; configurable via
// cfg.Overlay.AdvertiseIntervalSecs. Each run is contained: the submit
// it makes propagates through go-sdk code that trusts what peers send,
// so a panic there is logged and the loop goes on.
func runSyncAdvertisements(ctx context.Context, eng *engine.Engine, logger *slog.Logger, intervalSecs int, states ...*goodneighbour.State) {
	if intervalSecs <= 0 {
		intervalSecs = 1800
	}
	run := func() error {
		return syncAdvertisementsOnce(ctx, eng, logger, states...)
	}
	if err := run(); err != nil {
		logger.Error("initial SyncAdvertisements failed", "error", err)
	}
	logger.Info("SyncAdvertisements loop started", "interval_secs", intervalSecs)
	ticker := time.NewTicker(time.Duration(intervalSecs) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := run(); err != nil {
				logger.Error("SyncAdvertisements failed", "error", err)
			}
		}
	}
}

// runGASPSync ticks the standard-path GASP sync (syncStandardPeersOnce, the
// pinned engine's StartGASPSync walk with Anvil's page loop and per-pair
// backoff) at the configured cadence.
// The canonical sync pulls peer state for each subscribed topic; new
// admits propagate into our local index. v3.0.0-v3.0.6 hardcoded 5 min
// (upstream overlay-express default) which translated to ~3 Mbps
// sustained RX on small VPSes because the canonical engine re-pulls
// advertisements with since=0 each cycle (no cursor persistence yet —
// v3.0.8 candidate work). v3.0.7 makes this configurable + bumps
// default to 1800s (30 min) — cuts bandwidth ~6x without meaningfully
// degrading freshness, since topic admissions aren't high-rate. 0 or
// unset → default 1800. Operators wanting tighter discovery can dial
// down; aim for 60s as a practical floor. Each run is contained and bounded
// to ten minutes by default, as in
// runSyncAdvertisements: its SHIP lookups and peer fetches run go-sdk
// code that trusts what peers send.
const defaultGASPSyncRunTimeoutSecs = 600

func runGASPSync(ctx context.Context, eng *engine.Engine, logger *slog.Logger, intervalSecs int, tracker *gaspstatus.Tracker) {
	runGASPSyncWithTimeout(ctx, eng, logger, intervalSecs, defaultGASPSyncRunTimeoutSecs, 0, tracker)
}

// runGASPSyncWithTimeout bounds each complete sync run, including every
// serial topic, peer and page. A run that reaches this deadline ends so the
// next scheduled run can resume from durable peer state. Upstream records
// LastInteraction after each successful page (engine.go:1138-1154), and
// Anvil stores it under peer3:<host>:<topic>; a deadline during a page leaves
// the prior page cursor intact for retry. A (peer, topic) pair that fails or
// stalls sits out a backoff window that starts at one interval and doubles up
// to backoffMaxSecs (0 means the default).
func runGASPSyncWithTimeout(ctx context.Context, eng *engine.Engine, logger *slog.Logger, intervalSecs, runTimeoutSecs, backoffMaxSecs int, tracker *gaspstatus.Tracker) {
	if intervalSecs <= 0 {
		intervalSecs = 1800
	}
	if runTimeoutSecs <= 0 {
		runTimeoutSecs = defaultGASPSyncRunTimeoutSecs
	}
	backoff := newGASPSyncBackoff(intervalSecs, backoffMaxSecs)
	run := func(initial bool) {
		runGASPOnce(ctx, logger, tracker, "StartGASPSync", runTimeoutSecs, initial, func(runCtx context.Context, stats *gaspRunStats) error {
			return syncStandardPeersRun(runCtx, eng, http.DefaultClient, logger, tracker, backoff, stats)
		})
	}
	run(true)
	logger.Info("GASPSync loop started", "interval_secs", intervalSecs)
	ticker := time.NewTicker(time.Duration(intervalSecs) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run(false)
		}
	}
}
