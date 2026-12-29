package main

import (
	"bytes"
	"context"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/bond"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/diagnostics"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/feeds"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/netguard"
	anvilversion "github.com/BSVanon/Anvil/internal/version"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/libsv/go-p2p/wire"
)

// openMeshConnectionLog opens the mesh connection log with the configured
// file cap (mesh.connection_log_max_bytes; 0 keeps events in memory only).
func openMeshConnectionLog(cfg *config.Config, path string) (*anvilgossip.ConnectionLog, error) {
	return anvilgossip.NewConnectionLog(path, 50, anvilgossip.WithMaxFileBytes(cfg.Mesh.ConnectionLogMaxBytes))
}

func (rt *nodeRuntime) wireMesh() {
	cfg, logger, headerStore, broadcaster := rt.cfg, rt.logger, rt.headerStore, rt.broadcaster
	v3Eng, overlayDir, msgStore, nodeWallet := rt.v3Eng, rt.overlayDir, rt.msgStore, rt.nodeWallet
	identityPubHex, identityPrivKey, bondCheck := rt.identityPubHex, rt.identityPrivKey, rt.bondCheck
	envStore, mempool := rt.envStore, rt.mempool
	certGate := rt.certGate
	messagingPolicy, gossipMgr := buildStartupMessagingPolicy(cfg, v3Eng, overlayDir, msgStore, certGate, logger), (*anvilgossip.Manager)(nil)
	var startFeeds func(func() string)
	meshWanted := meshRuntimeWanted(cfg)
	if meshWanted && nodeWallet == nil {
		log.Printf("mesh disabled: identity.wif required for authenticated peering (seeds=%d)", len(cfg.Mesh.Seeds))
	}
	if meshWanted && nodeWallet != nil {
		peerClasses := configuredPeerClasses(cfg.Mesh.Classes)
		if cfg.Mesh.MinBondSats > 0 {
			bondCheck = configuredBondChecker(cfg.Mesh)
			log.Printf("bond required: %d sats minimum for mesh peering", cfg.Mesh.MinBondSats)
		}
		localPKSet := make(map[string]struct{}) // local pubkeys exempt from double-publish
		var localPKs []string
		if identityPubHex != "" {
			localPKSet[identityPubHex] = struct{}{}
			localPKs = append(localPKs, identityPubHex)
		}
		for _, pk := range cfg.Mesh.LocalPubkeys {
			pk = strings.ToLower(strings.TrimSpace(pk))
			if pk == "" {
				continue
			}
			if _, exists := localPKSet[pk]; exists {
				continue
			}
			localPKSet[pk] = struct{}{}
			localPKs = append(localPKs, pk)
		}
		var connLog *anvilgossip.ConnectionLog
		connLogPath := filepath.Join(cfg.Node.DataDir, "mesh", "connections.jsonl")
		if cl, err := openMeshConnectionLog(cfg, connLogPath); err != nil {
			log.Printf("mesh connection log disabled: %s", netguard.ErrorClass(err))
		} else {
			connLog = cl
			if cfg.Mesh.ConnectionLogMaxBytes == 0 {
				log.Printf("mesh connection log: file off (mesh.connection_log_max_bytes = 0), recent events kept in memory")
			} else {
				log.Printf("mesh connection log: file enabled (cap %d bytes)", cfg.Mesh.ConnectionLogMaxBytes)
			}
		}
		gossipMgr = anvilgossip.NewManager(anvilgossip.ManagerConfig{
			Wallet:           nodeWallet.Wallet(),
			EnvelopeFilter:   rt.sidecars,
			Store:            envStore,
			Logger:           logger,
			LocalInterests:   []string{""}, // match all topics — relay everything we store
			MaxSeen:          10000,
			OverlayDir:       overlayDir,
			BondChecker:      bondCheck,
			AllowedPeers:     cfg.Mesh.AllowedPeers,
			Closed:           cfg.Mesh.Closed,
			Classes:          peerClasses,
			Unlisted:         cfg.Mesh.Unlisted,
			Network:          cfg.BSV.ChainNetwork(),
			PrivateCensus:    cfg.Mesh.PrivateCensus,
			LocalPubkeys:     localPKs,
			ConnectionLog:    connLog,
			IdentityKey:      identityPrivKey,
			RatePerSec:       cfg.Mesh.RatePerSec,
			RateBurst:        cfg.Mesh.RateBurst,
			TxMempool:        anvilgossip.NewTxRelayMempool(mempool),
			CatchUpTopics:    []string{"anvil:catalog", "mesh:heartbeat"},
			PeerExchange:     cfg.Mesh.PeerExchange,
			MaxExchangePeers: cfg.Mesh.MaxExchangePeers,
			SeedURLs:         cfg.Mesh.Seeds,
			MaxPeers:         cfg.Mesh.MaxPeers,
			WatchPeers:       cfg.Ops.WatchedPeers(),
			PeerSilenceAfter: cfg.Ops.PeerSilenceAfterDuration(),
			OnEnvelope: func() func(*envelope.Envelope) {
				var firstData sync.Once
				return func(env *envelope.Envelope) {
					firstData.Do(func() {
						log.Printf("mesh: receiving live data from peers (first: %s)", env.Topic)
					})
					logger.Debug("mesh envelope received", "topic", env.Topic, "from", env.Pubkey[:16])

					mergePublicHeartbeatDemand(envStore, gossipMgr, env)
				}
			}(),
		})
		messagingPolicy = applyGossipMessagingPolicy(gossipMgr, cfg, messagingPolicy, msgStore)
		rt.addCleanup(gossipMgr.Stop)
		listener, err := reserveMeshListener(cfg.Node.Listen)
		if err != nil {
			fatalf("mesh listener: %v", err)
		}
		if listener != nil {
			rt.addCleanup(func() { _ = listener.Close() })
		}
		rt.startMesh = func() {
			meshURL := startMeshNetworking(context.Background(), cfg, gossipMgr, listener)
			if startFeeds != nil {
				startFeeds(meshURL)
			}
		}

		// TX mesh relay deprecated (post-Teranode: no mempool to relay).
		// Keeping code but not wiring announcers.

	}

	// SHIP re-announce at half the TTL so entries survive on remote directories
	if gossipMgr != nil {
		go func() {
			ticker := time.NewTicker(45 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				gossipMgr.ReannounceToAll()
			}
		}()
	}

	// Built-in feeds: heartbeat (60s) + block tip (10s poll)
	if cfg.Identity.WIF != "" && gossipMgr != nil {
		feedKey, err := ec.PrivateKeyFromWif(cfg.Identity.WIF)
		if err == nil {
			pub := feeds.NewPublisher(feedKey, envStore, gossipMgr.BroadcastHeartbeat, cfg.Node.Name, anvilversion.Version, logger)

			feedCtx, feedCancel := context.WithCancel(context.Background())
			rt.addCleanup(feedCancel)

			// Compute header sync lag (tip time → now) on each heartbeat tick
			// so consumers can see whether our local headers are current.
			headerLagFn := func() int {
				tip := headerStore.Tip()
				raw, err := headerStore.HeaderAtHeight(tip)
				if err != nil {
					return 0
				}
				var hdr wire.BlockHeader
				if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
					return 0
				}
				lag := int(time.Since(hdr.Timestamp).Seconds())
				if lag < 0 {
					return 0
				}
				return lag
			}

			// serviceHealthFn observes this node's own systemd service state
			// and an orphan-process scan to decide whether the anvil service
			// itself is operationally healthy. Consumers use this alongside
			// Broadcast (upstream) health to distinguish an ARC outage from
			// a local service meltdown — different remediations.
			serviceHealthFn := func() string {
				svcs, err := diagnostics.EnumerateAnvilServices()
				if err != nil {
					return "" // can't observe; omit field
				}
				// Choose the service that owns our API port (crude but works)
				// to avoid reporting our sibling's state.
				orphans, _ := diagnostics.FindOrphans()
				if len(orphans) > 0 {
					return "broken"
				}
				worst := "healthy"
				for _, s := range svcs {
					switch s.ActiveState {
					case "active":
						if s.NRestarts > 0 && worst == "healthy" {
							worst = "degraded"
						}
					case "activating":
						if worst != "broken" {
							worst = "degraded"
						}
					case "failed", "inactive":
						if diagnostics.IsCrashLooping(s) {
							worst = "broken"
						} else if worst == "healthy" {
							worst = "degraded"
						}
					}
				}
				return worst
			}

			upstreamFn := func() *feeds.UpstreamStatus {
				status := &feeds.UpstreamStatus{
					Broadcast:          broadcaster.UpstreamStatus(),
					HeadersSyncLagSecs: headerLagFn(),
					ServiceHealth:      serviceHealthFn(),
				}
				return status
			}

			apiURL := newHeartbeatAPIURL(cfg.Node.PublicURL, identityPubHex,
				func() bool { return gossipMgr.PublicPeerView().PublishTopology }, nil)
			startFeeds = func(meshURL func() string) {
				apiURL.Start(feedCtx, nil)

				go pub.RunHeartbeat(feedCtx, 60*time.Second, feeds.HeartbeatSources{
					HeightFn:         headerStore.Tip,
					PeersFn:          func() int { return gossipMgr.PublicPeerView().Count },
					TopicsFn:         heartbeatTopicsFn(envStore),
					DemandFn:         gossipMgr.DemandMap,
					WithheldTopicsFn: heartbeatWithheldTopicsFn(envStore),
					UpstreamFn:       upstreamFn,
					MeshURLFn:        meshURL,
					APIURLFn:         apiURL.Fn(),
					PrivatePeersFn:   gossipMgr.PrivateCensusPeers,
					ServicesFn:       heartbeatServicesFn(rt.sidecars, gossipMgr),
				})

				log.Printf("feeds: heartbeat (60s) publisher started")
			}
		}
	}

	rt.bondCheck = bondCheck
	rt.gossipMgr = gossipMgr
	rt.messagingPolicy = messagingPolicy
}

func meshRuntimeWanted(cfg *config.Config) bool {
	return cfg.Gateway.Enabled || len(cfg.Mesh.Seeds) > 0 || len(cfg.Mesh.Classes) > 0 || cfg.Node.Listen != ""
}

func configuredPeerClasses(classes []config.MeshClassConfig) []anvilgossip.PeerClass {
	peerClasses := make([]anvilgossip.PeerClass, 0, len(classes))
	for _, class := range classes {
		peers := make([]string, 0, len(class.Peers))
		for _, configuredPeer := range class.Peers {
			identity, _, _ := config.ParseMeshClassPeer(configuredPeer)
			peers = append(peers, identity)
		}
		peerClasses = append(peerClasses, anvilgossip.PeerClass{
			Name:           class.Name,
			Peers:          peers,
			ReceiveTopics:  append([]string(nil), class.ReceiveTopics...),
			SendTopics:     append([]string(nil), class.SendTopics...),
			SendDenyTopics: append([]string(nil), class.SendDenyTopics...),
			Exposure:       class.Exposure,
			RatePerSec:     class.RatePerSec,
			RateBurst:      class.RateBurst,
		})
	}
	return peerClasses
}

type bondOptions struct {
	cacheTTL, requestTimeout time.Duration
}

func configuredBondOptions(cfg config.MeshConfig) bondOptions {
	return bondOptions{cacheTTL: cfg.BondCacheTTLDuration(), requestTimeout: cfg.BondRequestTimeoutDuration()}
}

func configuredBondChecker(cfg config.MeshConfig) *bond.Checker {
	opts := configuredBondOptions(cfg)
	return bond.NewCheckerWithPolicy(cfg.MinBondSats, cfg.BondCheckURL, opts.cacheTTL, opts.requestTimeout)
}
