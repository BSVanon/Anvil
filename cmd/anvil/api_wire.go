package main

import (
	"log"
	"net/http"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/diagnostics"
	anvilgossip "github.com/BSVanon/Anvil/internal/gossip"
	mempoolpkg "github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/p2p"
	"github.com/BSVanon/Anvil/internal/spv"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

func paymentScriptsForAPI(nodeWallet *anvilwallet.NodeWallet) *anvilwallet.PaymentScriptStore {
	if nodeWallet == nil {
		return nil
	}
	return nodeWallet.PaymentScripts()
}

func earningsWithdrawerForAPI(nodeWallet *anvilwallet.NodeWallet) api.EarningsWithdrawer {
	if nodeWallet == nil {
		return nil
	}
	return nodeWallet
}

func walletDepositorForAPI(nodeWallet *anvilwallet.NodeWallet) api.WalletDepositor {
	if nodeWallet == nil {
		return nil
	}
	return nodeWallet
}

func (rt *nodeRuntime) wireAPI() {
	cfg, logger, headerStore, proofStore, envStore := rt.cfg, rt.logger, rt.headerStore, rt.proofStore, rt.envStore
	overlayDir, broadcaster, gossipMgr, arcClient := rt.overlayDir, rt.broadcaster, rt.gossipMgr, rt.arcClient
	nodeWallet, identityPubHex, identityPrivKey, bondCheck := rt.nodeWallet, rt.identityPubHex, rt.identityPrivKey, rt.bondCheck
	syncer, mpool, v3Handlers, legacyShim := rt.syncer, rt.mpool, rt.v3Handlers, rt.legacyShim
	proofFetcher, txFolder, providers, msgStore := rt.proofFetcher, rt.txFolder, rt.providers, rt.msgStore
	messagingPolicy, spends := rt.messagingPolicy, rt.spends
	certGate, certWatch, verifierWallet, gaspTracker := rt.certGate, rt.certWatch, rt.verifierWallet, rt.gaspTracker
	spentRoute := newSpentRouteWiring(cfg.Spent, spends, logger)
	paymentSatoshis, payeeScriptHex, err := wireX402Payment(cfg.API, cfg.Identity.WIF, nodeWallet)
	if err != nil {
		fatalError("x402 payment initialization failed. Check identity.wif and api.payment_satoshis", err)
	}
	var p2pTxFetcher *p2p.TxFetcher
	var p2pBlockFetcher *p2p.BlockTxFetcher
	if len(cfg.BSV.Nodes) > 0 {
		p2pTxFetcher = p2p.NewTxFetcher(cfg.BSV.Nodes, logger)
		p2pBlockFetcher = p2p.NewBlockTxFetcher(cfg.BSV.Nodes, logger)
		p2pBlockFetcher.SetCacheMaxBytes(cfg.Content.CacheMaxBytes)
		rt.addCleanup(p2pTxFetcher.Close)
	}
	validator := spv.NewValidator(headerStore)

	certificateAPI := wireAPICertificateGate(cfg, certGate, logger)
	contentCacheMaxBytes := cfg.Content.CacheMaxBytes
	contentCacheTTL, contentFetchTimeout := contentOperationalOptions(cfg.Content)
	var gatewayAPIIPs []string
	if cfg.Gateway.Enabled {
		gatewayAPIIPs = cfg.Gateway.APIIPs
	}
	memberGASP := api.MemberGASPConfig{}
	if v3Handlers != nil {
		memberGASP = api.MemberGASPConfig{
			SyncResponse: http.HandlerFunc(v3Handlers.MemberRequestSyncResponse),
			ForeignNode:  http.HandlerFunc(v3Handlers.MemberRequestForeignGASPNode),
			AllowedPeers: cfg.Mesh.AllowedPeers,
		}
	}
	trafficConfig := rt.wireTraffic()
	queues := rt.openQueues(payeeScriptHex)
	if gossipMgr != nil {
		gossipMgr.SetCapboxStore(queues)
	}
	pushHub := rt.openPush()
	storageStore, storageOptions := rt.openStorage()
	rt.hostStore = storageStore
	ohttpGateway, err := rt.openOHTTP()
	if err != nil {
		fatalError("OHTTP gateway initialization failed. Check ohttp and node.data_dir", err)
	}
	channelService, err := rt.openChannels()
	if err != nil {
		fatalError("payment channels initialization failed. Check channels and node.data_dir", err)
	}
	admin := rt.adminConfig()
	admin.WalletSpenders = func() []string {
		return walletSpenders(cfg, !cfg.Storage.Enabled && storageStore != nil && storageStore.UnexpiredFileCount() > 0)
	}
	srv := api.NewServer(api.ServerConfig{
		Traffic:       trafficConfig,
		HeaderStore:   headerStore,
		ProofStore:    proofStore,
		EnvelopeStore: envStore,
		OverlayDir:    overlayDir,
		Validator:     validator,
		Broadcaster:   broadcaster,
		GossipMgr:     gossipMgr,
		PublicationPolicy: anvilgossip.NewPublicationPolicy(anvilgossip.PublicationPolicyConfig{
			Manager: gossipMgr, AllowedPeers: cfg.Mesh.AllowedPeers, Closed: cfg.Mesh.Closed,
			Classes: configuredPeerClasses(cfg.Mesh.Classes), Unlisted: cfg.Mesh.Unlisted,
			LocalIdentity: identityPubHex,
		}),
		AuthToken:              cfg.API.AuthToken,
		RateLimit:              cfg.API.RateLimit,
		TrustProxy:             cfg.API.TrustProxy,
		TrustProxyHops:         cfg.API.TrustProxyHops,
		MessageboxRateLimit:    cfg.API.MessageboxRateLimit,
		MessageboxRateBurst:    cfg.API.MessageboxRateBurst,
		BRC31CertificateWait:   cfg.API.BRC31CertificateWaitDuration(),
		BRC31PendingSessionTTL: cfg.API.BRC31PendingSessionTTLDuration(),
		BRC31MaxSessions:       cfg.API.BRC31MaxSessionsLimit(),
		BRC31MaxPerSource:      cfg.API.BRC31MaxSessionsPerSourceLimit(),
		BRC31MaxPerIdentity:    cfg.API.BRC31MaxSessionsPerIdentityLimit(),
		PaymentSatoshis:        paymentSatoshis,
		PayeeScriptHex:         payeeScriptHex,
		Earnings: api.EarningsServerConfig{
			LegacyFixedPayee: cfg.Payment.LegacyFixedPayee,
			PaymentScripts:   paymentScriptsForAPI(nodeWallet),
			Withdrawer:       earningsWithdrawerForAPI(nodeWallet),
			Depositor:        walletDepositorForAPI(nodeWallet),
			BondMinSats:      cfg.Bond.MinSats,
			PaymentOff:       paymentOffForAPI(cfg, nodeWallet),
		},
		AllowPassthrough:     cfg.API.AppPayments.AllowPassthrough,
		AllowSplit:           cfg.API.AppPayments.AllowSplit,
		AllowTokenGating:     cfg.API.AppPayments.AllowTokenGating,
		MaxAppPriceSats:      cfg.API.AppPayments.MaxAppPriceSats,
		EndpointPrices:       endpointPricesWithStorage(endpointPricesWithRelay(cfg.API.EndpointPrices, cfg.Relay), storageOptions, storagePublicURL(cfg.Node.PublicURL)),
		ARCClient:            arcClient,
		HeaderStaleAfterSecs: cfg.BSV.HeaderStaleAfterSecs,
		Logger:               logger,
		NodeName:             cfg.Node.Name,
		IdentityPub:          identityPubHex,
		BondChecker:          bondCheck,
		ExplorerOrigin:       cfg.API.ExplorerOrigin,
		ExplorerPublisher:    cfg.API.ExplorerPublisher,
		AppPublishers:        cfg.API.AppPublisherMap(),
		Contact:              cfg.Node.Contact,
		PublicURL:            storagePublicURL(cfg.Node.PublicURL),
		IsolatedHost:         cfg.Content.IsolatedHost,
		GatewayAPIIPs:        gatewayAPIIPs,
		HeaderSyncStatus:     syncer.Stats,
		ServiceHealthFn: func() string {
			orphans, _ := diagnostics.FindOrphans()
			if len(orphans) > 0 {
				return "broken"
			}
			svcs, err := diagnostics.EnumerateAnvilServices()
			if err != nil {
				return ""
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
		},
		SPVProofSource: func() string {
			if cfg.ARC.Enabled {
				return "arc+woc-fallback"
			}
			return "woc"
		}(),
		Watcher: func() *mempoolpkg.Watcher {
			if mpool != nil {
				return mpool.watcher
			}
			return nil
		}(),
		ProofFetcher:         proofFetcher,
		TxFolder:             txFolder,
		Providers:            providers,
		ContentCacheMaxBytes: &contentCacheMaxBytes,
		ContentCacheTTL:      contentCacheTTL,
		ContentFetchTimeout:  contentFetchTimeout,
		SSEHeartbeat:         cfg.API.SSEHeartbeatDuration(),
		ProofRefreshInterval: cfg.API.ProofRefreshIntervalDuration(),
		P2PTxSource:          p2pTxFetcher,
		P2PBlockSource:       p2pBlockFetcher,
		MsgStore:             msgStore,
		MessagingPolicy:      messagingPolicy, // see its doc comment
		CertificateGate:      certificateAPI,
		SpentChecker:         spentRoute.checker,
		SpentRatePerMin:      spentRoute.ratePerMin,
		MemberGASP:           memberGASP,
		SigningKey:           identityPrivKey,
		Wallet:               verifierWallet,
		HeaderLookup: func(height int) string {
			if height < 0 {
				return ""
			}
			hash, err := headerStore.HashAtHeight(uint32(height)) // #nosec G115 // guarded by < 0 check above
			if err != nil || hash == nil {
				return ""
			}
			return hash.String()
		},
		CustomCapabilities: cfg.Capabilities.Custom,
		DataDir:            cfg.Node.DataDir,
		Admin:              admin,
		StorageSubmit:      rt.storageSubmitter(),
		StorageUnlisted:    !storageListsFiles(cfg),
	})
	rt.addCleanup(srv.Close)
	srv.SetChannels(channelService)
	srv.SetQueues(queues)
	srv.SetPush(pushHub)
	srv.SetRelay(newOwnerRelay(rt.cfg.Relay))
	srv.SetRelayAccess(rt.cfg.Relay.Allow, rt.cfg.Relay.AllowedIdentities)
	srv.SetOHTTP(ohttpGateway, cfg.OHTTP.MaxRequestBytes, cfg.OHTTP.MaxResponseBytes,
		cfg.OHTTP.MaxInFlight, cfg.OHTTP.SharedLimitFactor)
	srv.SetStorage(storageStore, storageOptions)
	srv.SetStorageAccess(cfg.Storage.Allow, cfg.Storage.AllowedIdentities)
	adminPollDone := make(chan struct{})
	rt.addCleanup(func() { close(adminPollDone) })
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				srv.PollAdminOperatorKeys()
			case <-adminPollDone:
				return
			}
		}
	}()
	go runSettingsSelfRestart(srv, adminPollDone)
	attachSpendVerification(srv, spends, certWatch)
	if nodeWallet != nil {
		nodeWallet.RegisterRoutes(srv.Mux(), srv.RequireAuth)
	}

	if gossipMgr != nil { // SSE notifications from mesh
		gossipMgr.SetOnEnvelopeHook(srv.NotifyEnvelope)

		// Periodic demand decay (halve counters every 5 min)
		go func() {
			ticker := time.NewTicker(5 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				gossipMgr.DecayDemand()
			}
		}()
	}

	// The canonical v3 engine and legacy /overlay/* compatibility shim
	// own all overlay-protocol HTTP routes. Mesh routes
	// (/overlay/lookup, /overlay/register, /overlay/deregister) stay
	// registered by internal/api/server.go and are unaffected.
	//
	// CorsWrap is REQUIRED for both registrations so browser callers
	// (browser callers and future SDK consumers) get the
	// canonical Access-Control-* headers — including the canonical
	// x-includes-off-chain-values + x-aggregation custom headers
	// required custom headers.
	if v3Handlers != nil {
		v3Handlers.Register(srv.Mux(), srv.CorsWrap)
	}
	if legacyShim != nil {
		legacyShim.Register(srv.Mux(), srv.CorsWrap)
	}

	// Subsystem health checks — surfaced in /status warnings
	if nodeWallet != nil {
		registerWalletFundingHealth(srv, admin.WalletSpenders, nodeWallet.SpendableOutputCount)
	} else if cfg.Identity.WIF != "" {
		srv.RegisterHealthCheck("wallet", func() string {
			return "wallet failed to initialize — check logs, CGO may be disabled"
		})
	}
	if mpool != nil && mpool.monitor != nil {
		srv.RegisterHealthCheck("mempool_monitor", func() string {
			stats := mpool.monitor.Stats()
			if !stats.Connected {
				return "mempool monitor disconnected from BSV peer (auto-reconnect active)"
			}
			return ""
		})
	}
	srv.RegisterOperatorHealthCheck("topic_rule_pin_cap", envStore.PinCapWarning)
	if nodeWallet != nil {
		// BRC-105 payment records left by a stop or an unfinished insertion
		// are retried on the scan cadence and reported while any is left.
		nodeWallet.OnScan(srv.RetryBRC105Payments)
		srv.RegisterOperatorHealthCheck("brc105_recovery", srv.BRC105RecoveryWarning)
	}
	registerSyncBackoffHealthCheck(srv, gaspTracker)
	if namedPeers := sanitizeNamedPeers(cfg.Overlay.NamedPeers); len(namedPeers) > 0 {
		srv.RegisterOperatorHealthCheck("overlay_member_sync", func() string {
			return memberGASPHealthWarning(namedPeers, cfg.Mesh.AllowedPeers, nil)
		})
		if gaspTracker != nil {
			srv.RegisterOperatorHealthCheck("overlay_member_peer", gaspTracker.PeerRefusalWarning)
		}
	}

	gatewayProofFetcher := newGatewayProofFetcher(arcClient, logger, txFolder, providers, headerStore)
	startSidecars := rt.prepareSidecars(srv)
	handler, startGateway := prepareGateway(cfg, srv, logger, trackingDeps{headerStore, proofStore, gatewayProofFetcher, broadcaster, gossipMgr, envStore, identityPrivKey, providers, spends.verify}, rt)
	startSidecars()
	if rt.startMesh != nil {
		rt.startMesh()
	}
	if rt.startGASP != nil {
		rt.startGASP(gaspDiscoveryPolicy{
			scope: cfg.Overlay.GASPPeers, self: identityPubHex, meshIdentities: srv.MeshPeerIdentities,
			namedIdentities: namedMeshIdentities(cfg, gossipMgr),
		})
	}
	startGateway()
	listening := make(chan struct{})
	if cfg.API.TLSCert != "" && cfg.API.TLSKey != "" {
		tlsSrv := newTLSAPIServer(cfg.Node.APIListen, handler)
		tlsSrv.BaseContext = identityListenerReady(listening)
		rt.registerHTTPServer(tlsSrv)
		go func() {
			log.Printf("REST API listening (TLS)")
			if err := tlsSrv.ListenAndServeTLS(cfg.API.TLSCert, cfg.API.TLSKey); err != nil && err != http.ErrServerClosed {
				fatalError("REST API TLS listener failed. Check node.api_listen, api.tls_cert and api.tls_key", err)
			}
		}()
	} else {
		apiSrv := newAPIServer(cfg.Node.APIListen, handler)
		apiSrv.BaseContext = identityListenerReady(listening)
		rt.registerHTTPServer(apiSrv)
		go func() {
			log.Printf("REST API listening (no TLS — use reverse proxy for production)")
			if err := apiSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				fatalError("REST API listener failed. Check node.api_listen", err)
			}
		}()
	}

	rt.startIdentityVerification(listening)

	rt.p2pTxFetcher = p2pTxFetcher
	rt.p2pBlockFetcher = p2pBlockFetcher
	rt.srv = srv
}
