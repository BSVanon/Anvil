package api

import "net/http"

func (s *Server) routes() {
	// Root redirects to Explorer when configured
	s.mux.HandleFunc("GET /{$}", cors(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/explorer", http.StatusFound)
	}))
	s.mux.HandleFunc("GET /status", s.openRead(s.handleStatus))
	s.mux.HandleFunc("GET /stats", s.openRead(s.handleStats))
	s.mux.HandleFunc("GET /mesh/status", s.openPublic(s.handleMeshStatus))
	s.mux.HandleFunc("GET /mesh/nodes", s.openPublic(s.handleMeshNodes))
	s.mux.HandleFunc("GET /headers/tip", s.openRead(s.handleHeadersTip))
	s.mux.HandleFunc("GET /headers/range", s.openRead(s.handleHeadersRange))
	// Chaintracks-compatible SPV header source for the SendBSV wallet's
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
	s.mux.HandleFunc("GET /tx/{txid}/beef", s.openRead(s.handleGetBEEF))
	// Confirmation-count status: openPublic (free/portable) so SPV consumers can
	// offload "did my tx confirm?" polling from external explorers onto any node.
	s.mux.HandleFunc("GET /tx/{txid}/status", s.openPublic(s.handleTxStatus))
	s.mux.HandleFunc("GET /tx/{txid}/{vout}/spent", s.openPublic(s.handleSpent))
	s.mux.HandleFunc("GET /data", s.openRead(s.handleQueryData))
	s.mux.HandleFunc("GET /data/subscribe", s.openRead(s.handleSubscribe))
	s.mux.HandleFunc("DELETE /data", s.requireAuth(s.handleDeleteData))
	s.mux.HandleFunc("GET /overlay/lookup", s.openRead(s.handleOverlayLookup))

	// Topic + identity discovery (v2.0)
	s.mux.HandleFunc("GET /topics", s.openRead(s.handleListTopics))
	s.mux.HandleFunc("GET /topics/{topic...}", s.openRead(s.handleGetTopic))
	s.mux.HandleFunc("GET /identity/{pubkey}", s.openRead(s.handleGetIdentity))

	// Always register x402 discovery — shows pricing even when free (price=0).
	// Apps and Explorer use this to discover payment capabilities.
	s.mux.HandleFunc("GET /.well-known/x402", cors(s.handleX402Discovery))
	s.mux.HandleFunc("GET /.well-known/x402-info", cors(s.handleX402Info))
	s.mux.HandleFunc("GET /.well-known/anvil", s.openPublic(s.handleAnvilManifest))
	s.mux.HandleFunc("GET /.well-known/identity", cors(s.handleIdentity))
	s.mux.HandleFunc("GET /app/{name}", cors(s.handleAppRedirect))
	s.mux.HandleFunc("GET /explorer", cors(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("name", "Anvil Explorer")
		s.handleAppRedirectWithFallback(w, r, s.explorerOrigin)
	}))
	s.mux.HandleFunc("POST /bootstrap/block/{blockHash}", s.requireAuth(s.contentServer.BootstrapBlock))
	s.mux.HandleFunc("GET /content/{origin}", contentCachePolicy(s, s.openRead(s.contentServer.ServeContent)))

	// Address watching (mempool)
	s.mux.HandleFunc("POST /mempool/watch", s.requireAuth(s.handleAddWatch))
	s.mux.HandleFunc("DELETE /mempool/watch", s.requireAuth(s.handleRemoveWatch))
	s.mux.HandleFunc("GET /mempool/watch", s.openRead(s.handleListWatch))
	s.mux.HandleFunc("GET /mempool/watch/history", s.openRead(s.handleWatchHistory))
	s.mux.HandleFunc("GET /mempool/watch/subscribe", s.openRead(s.handleWatchSubscribe))

	// /broadcast accepts auth token OR x402 payment. Pre-wired for the wallet's
	// future x402 client — consumers
	// with auth tokens keep working unchanged.
	s.mux.HandleFunc("POST /broadcast", s.tipCredential(s.handleBroadcast, s.authOrPayBinary(s.handleBroadcast)))
	// POST /data accepts bearer auth OR x402 payment (if payment gate exists).
	// This lets third-party publishers submit envelopes by paying instead of
	// needing the operator's auth token.
	s.mux.HandleFunc("POST /data", s.authOrPay(s.handlePostData))
	s.mux.HandleFunc("OPTIONS /data", cors(func(w http.ResponseWriter, r *http.Request) {}))

	// StorageUploader calls `${host}/quote`
	// on each configured host to discover storage pricing. Anvil isn't a
	// canonical storage host yet (no /upload, no retention semantics, no
	// x402 quote pricing) — but unregistered routes return 404 without
	// CORS headers, which spams the wallet console with red errors and
	// leaves StorageUploader's resilience check unable to even reach a
	// clean "host unavailable" verdict. Returning a CORS-headered
	// `{status:"error"}` lets StorageUploader.getQuote() return null
	// cleanly (per StorageUploader.ts:152) and continue with other
	// hosts.
	//
	// Full canonical /quote + /upload support is not implemented; this is a
	// CORS-clean stub.
	s.mux.HandleFunc("POST /quote", cors(s.handleStorageQuoteStub))
	s.mux.HandleFunc("OPTIONS /quote", cors(func(w http.ResponseWriter, r *http.Request) {}))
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
