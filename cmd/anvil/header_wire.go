package main

import (
	"bytes"
	"errors"
	"flag"
	"log"
	"path/filepath"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/migrationmarker"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/p2p"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
	"github.com/libsv/go-p2p/wire"
)

var configWarningLogf = log.Printf

func logConfigWarnings(cfg *config.Config) {
	for _, warning := range cfg.Warnings {
		configWarningLogf("WARNING: %s", warning)
	}
}

func (rt *nodeRuntime) wireHeader() {

	// see internal/netguard. CLI subcommands return above and never install it.
	netguard.Install()

	configPath := flag.String("config", "anvil.toml", "path to config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatalConfigError("node config load failed", err)
	}
	mustConfigureNetwork(cfg) // before the first outbound dial
	applyOperatorOverlayHosts(cfg)
	rt.configPath = *configPath
	rt.restartCh = make(chan struct{}, 1)
	config.WarnRemovedProofSchemeSettings(cfg) // once, here only — not on every Load (anvil doctor prints its own advisory line)
	logConfigWarnings(cfg)
	rt.lockAdvertDataDir(cfg)
	tightenDataDirsAtStart(cfg.Node.DataDir) // before any store opens
	// Refuse another network's data dir, and record testnet at a testnet
	// node's first start, before any store opens (internal/chainnet).
	if err := chainnet.CheckDataDir(cfg.Node.DataDir, cfg.BSV.ChainNetwork(), true); err != nil {
		if errors.Is(err, chainnet.ErrDataDirNetwork) {
			fatalf("node data directory belongs to another network. Check bsv.network and use a matching node.data_dir", "network_mismatch", fixedReasonAttr(err))
		}
		fatalError("node data directory network check failed. Check bsv.network and node.data_dir", err)
	}
	migrationStarted := migrationmarker.Recorder(cfg.Node.DataDir, anvilversion.Version)

	mode, _ := logaddr.Parse(cfg.Log.ClientAddresses) // Load already validated it; a bad value is off
	logaddr.SetMode(mode)
	logger, repeats := installEngineLog(cfg.Log.RepeatLimitPerMinute)
	rt.goodNeighbour = goodneighbour.NewState(goodneighbour.Limits{
		AdvertMintsPerDay:     cfg.GoodNeighbour.AdvertMintsPerDay,
		SendsPerHostPerMinute: cfg.GoodNeighbour.SendsPerHostPerMinute,
		RefusalAlertPercent:   cfg.GoodNeighbour.RefusalAlertPercent,
	}, repeats)
	rt.addCleanup(netguard.SetOverlayTrafficHook(rt.goodNeighbour))

	log.Printf("anvil node %q v%s starting", cfg.Node.Name, anvilversion.Version)
	log.Printf("  mesh listener configured: %t", cfg.Node.Listen != "")
	log.Printf("  REST listener configured: %t", cfg.Node.APIListen != "")
	log.Printf("  bsv nodes:  %d configured", len(cfg.BSV.Nodes))
	log.Printf("  arc:        enabled=%v", cfg.ARC.Enabled)
	log.Printf("  overlay:    enabled=%v topics=%v gasp_sync=%v",
		cfg.Overlay.Enabled, cfg.Overlay.Topics, cfg.Overlay.EnableGASPSync)
	if cfg.API.AuthToken != "" {
		log.Printf("  auth:       configured (run 'anvil token' to display)")
	}
	configureAdmission(cfg) // logs the memory limit with the lines above
	go checkForUpdate(logger, cfg.Upgrade.Discovery)

	headerDir := filepath.Join(cfg.Node.DataDir, "headers")
	headerStore, err := headers.NewStoreForNetwork(headerDir, cfg.BSV.ChainNetwork())
	if err != nil {
		fatalError("header store open failed. Check node.data_dir/headers", err)
	}
	rt.addCleanup(func() { _ = headerStore.Close() })
	log.Printf("header store opened at height %d", headerStore.Tip())
	applyHeaderRules(headerStore, cfg.BSV) // header_rules.go

	syncer := headers.NewSyncerWithOptions(headerStore, cfg.Chain().WireNet, logger, p2p.Options{DialTimeout: cfg.BSV.DialTimeoutDuration(), ReadTimeout: cfg.BSV.ReadTimeoutDuration(), LargeTxReadTimeout: cfg.BSV.LargeTxReadTimeoutDuration(), WriteTimeout: cfg.BSV.WriteTimeoutDuration()}, cfg.BSV.HeaderPeerTimeoutDuration())
	// Header sync runs entirely in the background so the API binds immediately.
	// A from-genesis resync (e.g. after a doctor header rebuild) must never block
	// boot — blocking made the node return 502 for the whole catch-up and made
	// doctor's own rebuild look like it had failed. Every failure is logged
	// loudly: the old periodic loop swallowed errors with a bare `continue`,
	// which is exactly how a stalled sync stayed invisible for days.
	//
	// Validate the header-fallback peers up front. This feature omits DAA
	// validation, so an insecure (plaintext, non-loopback) peer would be a MITM
	// header-authority risk — reject those loudly and trust only https URLs.
	validHeaderPeers, rejectedHeaderPeers := config.FilterTrustedHeaderPeers(cfg.BSV.HeaderFallbackPeers)
	for range rejectedHeaderPeers {
		log.Printf("WARNING: ignoring header_fallback_peer — must be an https:// URL (or http://localhost for dev)")
	}
	if len(validHeaderPeers) > 0 {
		log.Printf("header self-heal: %d trusted fallback peer(s) available (used when BSV P2P is down or the stored tip is stale)", len(validHeaderPeers))
	}
	go func() {
		syncOnce := func() {
			before := headerStore.Tip()
			p2pOK := false
			for i, node := range cfg.BSV.Nodes {
				tip, err := syncer.SyncFrom(node)
				if err != nil {
					log.Printf("header sync from peer %d in effective bsv.nodes (see anvil doctor) failed: %s", i+1, netguard.ErrorClass(err))
					continue
				}
				p2pOK = true
				if tip > before {
					logger.Info("header sync", "from", before, "to", tip, "new", tip-before)
				}
				break
			}
			// Mesh header self-heal: consult a trusted HTTPS header peer when every
			// configured BSV P2P peer errored this round, or when a connected peer left
			// the stored tip stale. A healthy, advancing tip never calls the fallback,
			// so the baked-in peer does not become a fleet-wide polling endpoint.
			// SyncFromHTTPPeers tries each in order, skips a not-ahead or erroring peer
			// (non-terminal), and stops at the first that advances us.
			// Headers still pass PoW + most-work validation on apply; peers are
			// https-only and trusted to the same degree as [bsv] nodes (see config docs).
			tipStale := false
			if p2pOK && len(validHeaderPeers) > 0 {
				tipHeight := headerStore.Tip()
				raw, err := headerStore.HeaderAtHeight(tipHeight)
				if err != nil {
					log.Printf("header self-heal: read stored tip %d: %s", tipHeight, netguard.ErrorClass(err))
				} else {
					var tipHeader wire.BlockHeader
					if err := tipHeader.Deserialize(bytes.NewReader(raw)); err != nil {
						log.Printf("header self-heal: decode stored tip %d: %s", tipHeight, netguard.ErrorClass(err))
					} else {
						tipStale = tipIsStale(tipHeader.Timestamp.Unix(), time.Now().Unix(), cfg.BSV.HeaderStaleAfterSecs)
					}
				}
			}
			if (!p2pOK || tipStale) && len(validHeaderPeers) > 0 {
				if tip, advanced := syncer.SyncFromHTTPPeers(validHeaderPeers); advanced {
					logger.Info("header self-heal via fallback peer", "from", before, "to", tip, "new", tip-before)
				}
			}
		}
		syncOnce() // immediate first sync (non-blocking — we are in a goroutine)
		// Poll cadence bounds how far the tip can trail canonical (and how fast an
		// orphan reorgs out). Default 30s keeps headers within ~½-minute of the
		// chain; operators can tune via [bsv] header_sync_interval_secs.
		interval := time.Duration(cfg.BSV.HeaderSyncIntervalSecs) * time.Second
		if interval <= 0 {
			interval = 30 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			syncOnce()
		}
	}()

	rt.cfg = cfg
	rt.logger = logger
	rt.migrationStarted = migrationStarted
	rt.headerStore = headerStore
	rt.syncer = syncer
}
