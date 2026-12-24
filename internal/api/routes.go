package api

import "net/http"

func (s *Server) routes() {
	s.paidRoutePatterns = nil
	// Root redirects to Explorer when configured
	s.mux.HandleFunc("GET /{$}", cors(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/explorer", http.StatusFound)
	}))
	s.mountPaidRoute("GET /status", s.openRead(s.handleStatus))
	s.mountPaidRoute("GET /stats", s.openRead(s.handleStats))
	s.mux.HandleFunc("GET /mesh/status", s.openPublic(s.handleMeshStatus))
	s.mux.HandleFunc("GET /mesh/nodes", s.openPublic(s.handleMeshNodes))
	s.mountPaidRoute("GET /headers/tip", s.openRead(s.handleHeadersTip))
	s.mountPaidRoute("GET /headers/range", s.openRead(s.handleHeadersRange))
	// Chaintracks-compatible SPV header source for a wallet's
	// unmodified canonical ChaintracksServiceClient (see handlers_chaintracks.go).
	// Root-mounted with the {status,value} envelope so the wallet only repoints
	// its baseURL. Mounted via openPublic (CORS + rate-limit, NO payment/token
	// gate) so these public-infrastructure reads stay unauthenticated even on a
	// node with x402 pricing enabled — the contract requires no 402/token gate.
	s.mux.HandleFunc("GET /findHeaderHexForHeight", s.openPublic(s.handleFindHeaderHexForHeight))
	s.mux.HandleFunc("GET /findHeaderHexForBlockHash", s.openPublic(s.handleFindHeaderHexForBlockHash))
	s.mux.HandleFunc("GET /getPresentHeight", s.openPublic(s.handleGetPresentHeight))
	s.mux.HandleFunc("GET /getChain", s.openPublic(s.handleGetChain))
	s.mux.HandleFunc("GET /getInfo", s.openPublic(s.handleGetInfo))
	s.mux.HandleFunc("GET /findChainTipHeaderHex", s.openPublic(s.handleFindChainTipHeaderHex))
	s.mux.HandleFunc("GET /findChainTipHashHex", s.openPublic(s.handleFindChainTipHashHex))
	s.mux.HandleFunc("GET /getHeaders", s.openPublic(s.handleGetHeadersHex))
	// Chaintracks v2: the embeddable go-chaintracks route set
	// (routes/fiber/routes.go) that an Arcade installation mounts at
	// /chaintracks/v2 — the exact path Anvil uses — answering bare values
	// (no {status,value} envelope), a different wire shape from the v1
	// routes just above (see handlers_chaintracks_v2.go for the canonical
	// source citations). Same openPublic treatment: CORS + rate-limit, no
	// payment/token gate. v1 routes are unchanged.
	s.mux.HandleFunc("GET /chaintracks/v2/network", s.openPublic(s.handleChaintracksV2Network))
	s.mux.HandleFunc("GET /chaintracks/v2/tip", s.openPublic(s.handleChaintracksV2Tip))
	s.mux.HandleFunc("GET /chaintracks/v2/tip.bin", s.openPublic(s.handleChaintracksV2TipBinary))
	s.mux.HandleFunc("GET /chaintracks/v2/tip/stream", s.openPublic(s.handleChaintracksV2TipStream))
	s.mux.HandleFunc("GET /chaintracks/v2/reorg/stream", s.openPublic(s.handleChaintracksV2ReorgStream))
	// /height IS a canonical route (routes/fiber/routes.go:109 Register,
	// handleGetHeight impl at :306-316) — it's simply absent from the
	// *standalone* go-chaintracks server's route table (cmd/server/api.go),
	// which is not what Anvil mirrors here; see handleChaintracksV2Height's
	// doc comment.
	s.mux.HandleFunc("GET /chaintracks/v2/height", s.openPublic(s.handleChaintracksV2Height))
	// header/height/{height} and header/hash/{hash} also serve their own
	// ".bin" shape — see handlers_chaintracks_v2.go's doc comments on why
	// that isn't a separately-registered pattern.
	s.mux.HandleFunc("GET /chaintracks/v2/header/height/{height}", s.openPublic(s.handleChaintracksV2HeaderByHeight))
	s.mux.HandleFunc("GET /chaintracks/v2/header/hash/{hash}", s.openPublic(s.handleChaintracksV2HeaderByHash))
	s.mux.HandleFunc("GET /chaintracks/v2/headers", s.openPublic(s.handleChaintracksV2Headers))
	s.mux.HandleFunc("GET /chaintracks/v2/headers.bin", s.openPublic(s.handleChaintracksV2HeadersBinary))
	s.mountPaidRoute("GET /tx/{txid}/beef", s.openRead(s.handleGetBEEF))
	// Confirmation-count status: openPublic (free/portable) so SPV consumers can
	// offload "did my tx confirm?" polling from external explorers onto any node.
	s.mux.HandleFunc("GET /tx/{txid}/status", s.openPublic(s.handleTxStatus))
	s.mux.HandleFunc("GET /tx/{txid}/{vout}/spent", s.openPublic(s.handleSpent))
	s.mountPaidRoute("GET /data", s.openRead(s.handleQueryData))
	s.mountPaidRoute("GET /data/subscribe", s.openRead(s.handleSubscribe))
	s.mux.HandleFunc("DELETE /data", s.requireAuth(s.handleDeleteData))
	s.mountPaidRoute("GET /overlay/lookup", s.openRead(s.handleOverlayLookup))

	// Topic + identity discovery (v2.0)
	s.mountPaidRoute("GET /topics", s.openRead(s.handleListTopics))
	s.mountPaidRoute("GET /topics/{topic...}", s.openRead(s.handleGetTopic))
	s.mountPaidRoute("GET /identity/{pubkey}", s.openRead(s.handleGetIdentity))

	// Always register x402 discovery — shows pricing even when free (price=0).
	// Apps and Explorer use this to discover payment capabilities.
	s.mux.HandleFunc("GET /.well-known/x402", cors(s.handleX402Discovery))
	s.mux.HandleFunc("GET /.well-known/x402-info", cors(s.handleX402Info))
	s.mux.HandleFunc("GET /.well-known/anvil", s.openPublic(s.handleAnvilManifest))
	s.registerOHTTPRoutes()
	s.mux.HandleFunc("GET /.well-known/identity", cors(s.handleIdentity))
	s.registerChannelPublicRoutes()
	s.mux.HandleFunc("GET /app/{name}", cors(s.handleAppRedirect))
	s.mux.HandleFunc("GET /explorer", cors(func(w http.ResponseWriter, r *http.Request) {
		s.handleAppRedirectWithFallback(w, r, s.explorerOrigin)
	}))
	s.mux.HandleFunc("POST /bootstrap/block/{blockHash}", s.requireAuth(s.contentServer.BootstrapBlock))
	s.mux.HandleFunc("GET /content/{origin}", contentCachePolicy(s, s.openRead(s.contentServer.ServeContent)))
	s.mux.Handle("GET /content/{origin}/{path...}", contentCachePolicy(s, s.openRead(s.contentDirectory.ServeHTTP)))

	// Address watching (mempool)
	s.mux.HandleFunc("POST /mempool/watch", s.watchRoute(s.requireAuth(s.handleAddWatch), s.handleSidecarAddWatch))
	s.mux.HandleFunc("DELETE /mempool/watch", s.watchRoute(s.requireAuth(s.handleRemoveWatch), s.handleSidecarRemoveWatch))
	s.mountPaidRoute("GET /mempool/watch", s.openRead(s.handleListWatch))
	s.mountPaidRoute("GET /mempool/watch/history", s.openRead(s.handleWatchHistory))
	s.mountPaidRoute("GET /mempool/watch/subscribe", s.openRead(s.handleWatchSubscribe))

	// /broadcast accepts auth token OR x402 payment. Pre-wired for the wallet's
	// future x402 client — consumers
	// with auth tokens keep working unchanged.
	s.mountPaidRoute("POST /broadcast", s.tipCredential(s.handleBroadcast, s.authOrPayBinary(s.handleBroadcast)))
	// POST /data accepts bearer auth OR x402 payment (if payment gate exists).
	// This lets third-party publishers submit envelopes by paying instead of
	// needing the operator's auth token.
	s.mountPaidRoute("POST /data", s.authOrPay(s.handlePostData))
	s.mux.HandleFunc("OPTIONS /data", s.writePaidPreflight)

	// Storage host: POST /quote and GET /cdn/{objectID}, public (storage_routes.go).
	s.registerStorageRoutes()
	s.mux.HandleFunc("POST /overlay/register", s.requireAuth(s.handleOverlayRegister))
	s.mux.HandleFunc("POST /overlay/deregister", s.requireAuth(s.handleOverlayDeregister))

	// Node-signed publish (operator only — signs envelopes with node identity key)
	s.mux.HandleFunc("POST /node/publish", s.requireAuth(s.handleNodePublish))

	// BRC-33 messaging endpoints (point-to-point). When a node wallet is
	// available, serve them behind canonical BRC-31 mutual auth (per-identity,
	// no shared secret in public clients); otherwise fall back to the operator
	// token gate. See brc31_messagebox.go.
	if s.nodeWallet != nil {
		s.registerMessageboxBRC31()
	} else {
		s.registerMessageboxLegacy()
		s.registerStorageReadsLegacy()
		s.registerAdminLegacy()
	}
	// Capability queue sends: public, the secret in a header (queue_send.go).
	s.registerQueueSendRoutes()
	// Claim pool claims: public, an optional queue capability (pool_claim.go).
	s.registerPoolClaimRoutes()
	// Feed reads: public, the secret in a header (feed_read.go).
	s.registerFeedReadRoutes()
}

// openRead wraps a handler with CORS, rate limiting, token gating, and x402
