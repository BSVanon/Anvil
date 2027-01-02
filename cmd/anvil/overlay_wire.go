package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"time"

	anviloverlay "github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	declaredmigration "github.com/BSVanon/Anvil/internal/overlay/declared/migrationrun"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/lookups"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/txrelay"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/slap"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (rt *nodeRuntime) wireOverlay(open ...anviloverlay.DirectoryOpener) {
	cfg, logger, migrationStarted, headerStore, broadcaster := rt.cfg, rt.logger, rt.migrationStarted, rt.headerStore, rt.broadcaster

	// Anvil's overlay subsystem. The legacy in-process engine (legacy
	// internal/overlay.Engine) was removed; the
	// canonical v3 engine + legacy compat shim wired below replace it.
	// overlayDir survives because it owns the LevelDB shared with the
	// v3 engine + federation storage AND the Anvil-Mesh internal peer
	// directory (Bootstrap, ForEachSHIP, AddSHIPPeerFromGossip, etc.) —
	// these are NOT BRC-88 federation, they are Anvil's internal mesh
	// peer discovery for anvil-a/anvil-b coordination.
	// Canonical federation retired the BRC-88-equivalent paths (on-chain SHIP publish,
	// JungleBus SHIP/SLAP discovery) because those duplicate what
	// canonical federation now does; Anvil-Mesh internal discovery
	// stays.
	var overlayDir *anviloverlay.Directory
	var v3Eng *engine.Engine
	var v3Handlers *v3engine.Handlers
	var legacyShim *legacyshim.Shim
	var gaspTracker *gaspstatus.Tracker
	var shipStore *federation.SHIPStorage
	var slapStore *federation.SLAPStorage
	var anvilStore *anvilstorage.Storage
	var declaredLoaded []declared.Loaded
	var declaredServices map[string]*declaredlookup.LookupService
	var seedRefused []declared.Refused
	declaredBoot := operations.State{Loaded: make([]operations.Entry, 0), Refused: make([]operations.Refusal, 0)}
	if cfg.Overlay.Enabled {
		ovDir := filepath.Join(cfg.Node.DataDir, "overlay")
		_, overlayStatErr := os.Stat(ovDir)
		overlayExisted := overlayStatErr == nil
		if overlayStatErr != nil && !os.IsNotExist(overlayStatErr) {
			fatalError("overlay directory inspection failed. Check node.data_dir/overlay", overlayStatErr)
		}
		var err error
		overlayDir, err = anviloverlay.NewDirectory(ovDir, open...)
		if err != nil {
			fatalError("overlay directory open failed. Check node.data_dir/overlay", err)
		}
		rt.overlayDir = overlayDir
		rt.addCleanup(func() { _ = overlayDir.Close() })
		log.Printf("overlay directory opened (topics=%d)", len(cfg.Overlay.Topics))

		// v3.0.2: auto-migrate legacy v2 overlay data in-process on first boot from
		// a v2.x.x install. v2.x.x stored admitted outputs under the `ovl:` LevelDB
		// key family; the v3 canonical engine uses `ovl3:` instead. If we detect
		// legacy keys with no matching v3 records, we run the same migration as the
		// standalone `anvil overlay-migrate` subcommand BEFORE the v3 engine wires
		// up — the daemon serves traffic post-migration, not pre-migration.
		//
		// This breaks the v2→v3 upgrade chicken-and-egg: v2's upgrade.go
		// can't run the migrate hook (it predates v3), but the v3
		// daemon running afterwards CAN detect the state and self-heal.
		// Zero manual operator steps required for the v2→v3 transition.
		//
		// Fresh installs have neither family populated and boot
		// cleanly (early-return on legacyCount == 0). Already-migrated
		// nodes are skipped via the count-based comparison.
		closedOverlay := len(sanitizeNamedPeers(cfg.Overlay.NamedPeers)) > 0
		if err := autoMigrateLegacyOverlayKeys(overlayDir.DB(), logger, closedOverlay, migrationStarted); err != nil {
			fatalError("legacy overlay auto-migration failed. Check node.data_dir/overlay", err)
		}

		// Wire the v3 canonical engine and legacy compatibility
		// shim against the same LevelDB. headerStore is reused as the
		// chaintracker.ChainTracker (headers.Store satisfies the
		// interface directly).
		//
		// The federation surface (Advertiser, LookupResolver, GASP
		// SyncConfiguration, SHIP/SLAP trackers, Broadcaster) is wired
		// AFTER nodeWallet construction below — it needs the wallet
		// for admin-token PushDrop signing. The engine boots without
		// the federation fields populated and is upgraded in place
		// once nodeWallet is ready. Until then, outbound advertising
		// is dormant but inbound GASP routes are served normally.
		anvilStore = anvilstorage.NewForBoot(overlayDir.DB())
		skippedNodeSizes, err := anvilStore.BackfillGASPNodeSizes(context.Background(), func(processed int) {
			logger.Info("overlay GASP node-size backfill progress", "beef_records", processed)
		})
		if err != nil {
			fatalError("overlay GASP node size backfill failed. Check node.data_dir/overlay", err)
		}
		if skippedNodeSizes > 0 {
			logger.Warn("overlay GASP node-size backfill skipped unreadable records", "skipped_records", skippedNodeSizes)
		}
		if err := anvilStore.InitializeProvenance(context.Background(), closedOverlay); err != nil {
			fatalError("overlay provenance initialization failed. Check node.data_dir/overlay", err)
		}
		migrationSkipped, activationSkipped := anvilStore.ProvenanceSkippedRecords()
		if migrationSkipped > 0 || activationSkipped > 0 {
			logger.Warn("overlay provenance initialization skipped unreadable records", "migration_skipped_records", migrationSkipped, "public_index_skipped_records", activationSkipped)
		}
		seedResult, err := declaredmigration.Seed(context.Background(), declaredmigration.SeedOptions{
			DataDir: cfg.Node.DataDir, OverlayExisted: overlayExisted, Store: anvilStore,
			DB: overlayDir.DB(), TopicMaxBytes: cfg.Overlay.TopicMaxBytes, Logger: logger,
		})
		if err != nil {
			fatalError("declared topic migration seed failed. Check node.data_dir/overlay", err)
		}
		seedRefused = seedResult.Refused
		if v3engine.BuiltinTopicEnabled(cfg.Overlay.BuiltinTopics, topics.IdentityTopicName) {
			rt.reconcileIdentityEvidence(anvilStore, overlayDir.DB())
		}
		shipStore = federation.NewSHIPStorage(overlayDir.DB())
		slapStore = federation.NewSLAPStorage(overlayDir.DB())
		overlayConfig := &v3engine.Config{
			Storage:      anvilStore,
			HeadersStore: headerStore,
			LookupDB:     overlayDir.DB(),
			OnMessageBoxLookup: func(service *lookups.MessageBoxLookupService) {
				rt.messageBoxLookup = service
			},
			IdentityLookup:       rt.identityLookup,
			LookupIndexMarkerDir: ovDir,
			HostingURL:           cfg.Node.PublicURL,
			SHIPStorage:          shipStore,
			SLAPStorage:          slapStore,
			// Structured admission diagnostics — canonical topic managers
			// narrate per-output skip reasons (Debug) + no-op admits
			// (Warn) so a bounced token is diagnosable operator-side.
			Logger:                logger,
			DeclaredDir:           filepath.Join(cfg.Node.DataDir, "topics"),
			BuiltinTopics:         cfg.Overlay.BuiltinTopics,
			UHRPLegacyRefuse:      !cfg.Overlay.UHRPLegacyAdmit,
			TopicMaxBytes:         cfg.Overlay.TopicMaxBytes,
			TopicQuotaWarnPercent: cfg.Overlay.TopicQuotaWarnPercent,
			NetworkCheck:          broadcaster.NetworkAdmissionCheck(headerStore),
			SeedRefused:           seedRefused,
			Sidecars:              rt.sidecars,
			OnDeclaredLoad: func(loaded []declared.Loaded, refused []declared.Refused, services map[string]*declaredlookup.LookupService, suggested map[string]bool) {
				declaredLoaded, declaredServices = loaded, services
				declaredBoot.Loaded = make([]operations.Entry, 0, len(loaded))
				for _, item := range loaded {
					entry := operations.EntryFromLoaded(item)
					entry.ReindexSuggested = suggested[entry.Manager]
					declaredBoot.Loaded = append(declaredBoot.Loaded, entry)
				}
				declaredBoot.Refused = make([]operations.Refusal, 0, len(refused))
				for _, item := range refused {
					declaredBoot.Refused = append(declaredBoot.Refused, operations.Refusal{File: item.File, Fingerprint: item.Fingerprint, Code: string(item.Code), Message: item.Message, Location: item.Location})
				}
				suggestedTopics := make([]string, 0, len(suggested))
				for manager := range suggested {
					suggestedTopics = append(suggestedTopics, manager)
				}
				health.Default.SetDeclaredReindexSuggested(suggestedTopics)
			},
			// Wrap Anvil's broadcaster in the canonical SDK adapter so
			// the v3 engine's Submit pipeline propagates SHIP/SLAP
			// advertisement transactions through to ARC. Without this,
			// the engine admits ads locally but they never reach the
			// chain; canonical federation peers would never see our
			// advertisements via SLAP discovery.
			Broadcaster: rt.newOverlayBroadcaster(broadcaster),
		}
		identityKey, identityErr := ec.PrivateKeyFromWif(cfg.Identity.WIF)
		var identityHex string
		if identityErr == nil {
			identityHex = fmt.Sprintf("%x", identityKey.PubKey().Compressed())
		}
		v3Eng, rt.advertRetentionBoot = newOverlayWithAdvertRetention(overlayConfig, &declaredBoot, overlayExisted, logger, identityHex)
		rt.cleanups = append(rt.cleanups, v3engine.StartCompletionRetries(v3Eng, time.Now))
		health.Default.SetDeclaredQuotaSource(func() []health.TopicQuota {
			managers := make([]string, 0, len(declaredLoaded))
			services := make(map[string]*declaredlookup.LookupService, len(declaredLoaded))
			for _, item := range declaredLoaded {
				managers = append(managers, item.Decl.Manager)
				services[item.Decl.Manager] = declaredServices[item.Decl.Service]
			}
			return v3engine.DeclaredTopicQuotasWithRefusals(anvilStore, managers, cfg.Overlay.TopicMaxBytes, services)
		})
		v3Handlers = v3engine.NewHandlers(v3Eng)
		v3Handlers.SetDeclaredModes(declaredLoaded)
		v3Handlers.Logger = logger
		gaspInterval := cfg.Overlay.GASPSyncIntervalSecs
		if gaspInterval <= 0 {
			gaspInterval = 1800
		}
		gaspTracker = gaspstatus.New(gaspInterval)
		// Canonical POST /lookup carries the same GASP readiness headers as the
		// legacy /overlay/query, so a caller can judge how settled this node's
		// synced view is when weighing a lookup answer.
		v3Handlers.SyncStatus = gaspTracker.Snapshot
		parsers := legacyshim.BuiltinParsers()
		metadata := make(map[string]func(*transaction.Outpoint) (json.RawMessage, bool, error))
		serviceTopics := legacyshim.BuiltinServiceTopics()
		for _, loaded := range declaredLoaded {
			service := declaredServices[loaded.Decl.Service]
			if service == nil {
				continue
			}
			serviceTopics[loaded.Decl.Service] = []string{loaded.Decl.Manager}
			metadata[loaded.Decl.Service] = func(outpoint *transaction.Outpoint) (json.RawMessage, bool, error) {
				return service.CompatibilityMetadata(outpoint)
			}
		}
		readinessTopics := maps.Clone(serviceTopics)
		readinessTopics[ship.Service] = []string{ship.Topic}
		readinessTopics[slap.Service] = []string{slap.Topic}
		topicSync := &gaspstatus.LookupReadiness{Tracker: gaspTracker, ServiceTopics: readinessTopics, Completion: overlayLookupCompletion{anvilStore, rt.identityLookup}}
		v3Handlers.TopicSync = topicSync
		legacyShim = &legacyshim.Shim{
			Engine:        v3Eng,
			Parsers:       parsers,
			Metadata:      metadata,
			ServiceTopics: serviceTopics,
			TopicSync:     topicSync,
			// /overlay/query readiness headers: report how current+complete this
			// node's federation-synced view is, so callers can tell "ready +
			// genuinely absent" from "not yet synced". gaspTracker is flipped to
			// enabled + stamped by runGASPSync once the sync loop launches.
			SyncStatus: func() legacyshim.OverlaySyncStatus {
				s := gaspTracker.Snapshot()
				return legacyshim.OverlaySyncStatus{
					GASPEnabled:      s.Enabled,
					GASPInitialDone:  s.InitialSyncDone,
					GASPLastSyncUnix: s.LastSyncUnix,
					GASPIntervalSecs: s.IntervalSecs,
				}
			},
		}
		log.Printf("v3 canonical engine wired (%d topics, %d lookup services)",
			len(v3Eng.ListTopicManagers()), len(v3Eng.ListLookupServiceProviders()))

		if cfg.Identity.WIF != "" { // local SHIP bootstrap
			if identityErr != nil {
				warnStartupError(slog.Default(), "overlay bootstrap: invalid WIF", identityErr)
			} else {
				domain := cfg.Node.PublicURL
				if domain == "" {
					domain = cfg.Node.Listen
				}

				localDomains := map[string]string{domain: identityHex}
				if cleaned := overlayDir.CleanupOnBoot(localDomains, cfg.Overlay.Topics, logger); cleaned > 0 {
					log.Printf("overlay: cleaned %d stale SHIP entries on boot", cleaned)
				}

				_ = anviloverlay.Bootstrap(overlayDir, identityKey, domain, cfg.Node.Name, anvilversion.Version, cfg.Overlay.Topics, logger)
			}
		}

		go func() { // SHIP TTL sweep
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				if n := overlayDir.SweepExpired(); n > 0 {
					logger.Info("overlay: swept expired SHIP entries", "count", n)
				}
			}
		}()

		// The JungleBus subscription block is retired. The bespoke
		// path used JungleBus to discover other anvil-mesh nodes' SHIP
		// admin tokens on-chain; canonical BRC-88 SLAP discovery via
		// go-sdk's LookupResolver (with DEFAULT_SLAP_TRACKERS or
		// operator-configured SHIP/SLAP trackers) now does the same
		// thing using the canonical primitive. cfg.JungleBus is still
		// loaded for backwards compat but no longer wired to SHIP/SLAP
		// — operators with a JungleBus.Enabled=true config see no
		// side effect from the leftover setting; a future config
		// audit can decide whether to deprecate the section entirely.
	}

	rt.v3Eng = v3Eng
	rt.v3Handlers = v3Handlers
	rt.legacyShim = legacyShim
	rt.declaredBoot = declaredBoot
	rt.gaspTracker = gaspTracker
	rt.shipStore = shipStore
	rt.slapStore = slapStore
	rt.anvilStore = anvilStore
}

func (rt *nodeRuntime) startMessageBoxIndex() {
	if rt.messageBoxLookup != nil {
		rt.addCleanup(rt.messageBoxLookup.StartPublicAdvertIndex(rt.anvilStore))
	}
}

func (rt *nodeRuntime) newOverlayBroadcaster(broadcaster *txrelay.Broadcaster) *txrelay.SDKBroadcaster {
	rt.overlayBroadcast = txrelay.NewSDKBroadcaster(broadcaster)
	return rt.overlayBroadcast
}
