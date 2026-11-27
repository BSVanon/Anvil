package api

import (
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/bond"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/BSVanon/Anvil/internal/version"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/libsv/go-p2p/chaincfg/chainhash"
	"github.com/libsv/go-p2p/wire"
)

// headerStore is the subset of the header chain used by API handlers. Keeping
// it narrow makes the hash-index/reorg guard independently testable.
type headerStore interface {
	AddHeaders(uint32, []*wire.BlockHeader) error
	Close() error
	HashAtHeight(uint32) (*chainhash.Hash, error)
	HeaderAtHeight(uint32) ([]byte, error)
	HeightForHash(*chainhash.Hash) (uint32, error)
	RangeHeaders(uint32, uint32) ([][]byte, uint32, error)
	// RangeHeadersTruncated backs the chaintracks v2 /headers and
	// /headers.bin routes only — see its doc comment in
	// internal/headers/store.go for why it never errors past tip.
	RangeHeadersTruncated(uint32, uint32) ([][]byte, uint32, error)
	Tip() uint32
	Work() *big.Int
	// SubscribeTip/SubscribeReorg feed the chaintracks v2 SSE routes
	// (handlers_chaintracks_v2_sse.go) from internal/headers.Store's
	// broadcaster seam (feed.go).
	SubscribeTip(chan uint32) func()
	SubscribeReorg(chan headers.ReorgNotice) func()
}

type beefFetcher interface {
	FetchBEEF(string) ([]byte, string, error)
	TxStatus(string) (*spv.TxStatusResult, error)
}

// Server is the Anvil REST API server.
type Server struct {
	headerStore       headerStore
	proofStore        *spv.ProofStore
	envelopeStore     *envelope.Store
	overlayDir        *overlay.Directory
	validator         *spv.Validator
	broadcaster       *txrelay.Broadcaster
	gossipMgr         *gossip.Manager
	rateLimiter       *RateLimiter
	messageboxLimiter *RateLimiter
	paymentGate       *PaymentGate
	tokenGate         *TokenGate
	logger            *slog.Logger
	mux               *http.ServeMux
	authToken         string
	nodeName          string
	identityPub       string
	bondChecker       *bond.Checker
	contentServer     *content.Server
	explorerOrigin    string
	publicURL         string // HTTPS public URL — used for /app/ redirects so wallet connections work
	meshTopicCache    *topicCache
	headerSyncStatus  func() headers.SyncStats
	serviceHealthFn   func() string
	spvProofSource    string
	sseHub            *envelopeHub
	msgHub            *messageHub
	watcher           *mempool.Watcher
	proofFetcher      beefFetcher
	proofRefreshMu    sync.Mutex
	proofRefreshes    map[string]time.Time
	proofRefreshSlots chan struct{}
	msgStore          *messaging.Store
	signingKey        *ec.PrivateKey // node identity key for signing envelopes
	healthChecks      []HealthCheck  // registered subsystem health checks
	customCaps        []map[string]interface{}
	nodeWallet        sdk.Interface           // go-sdk wallet for canonical BRC-31 messagebox auth (nil if mesh/wallet disabled)
	msgSessions       *sessionTokenStore      // 2a: per-identity SSE session tokens minted from a BRC-31 handshake
	messageboxBRC31   bool                    // true when messagebox routes are served behind canonical BRC-31 mutual auth
	gatewayStatsFn    func() map[string]int64 // optional: merged into GET /stats under "gateway" — see SetGatewayStats
	messagingPolicy   MessagingPolicy         // see MessagingPolicy's doc comment
	certificateGate   CertificateAdmission
	tracking          trackingSlot     // POST /broadcast's tip credential; see SetTipCredential
	spendWatch        spendWatchStatus // GET /status's spend_watch; see SetSpendWatchStatus
}

// HealthCheck is a named subsystem health probe; an empty result is healthy.
type HealthCheck struct {
	Name  string
	Check func() string
}

// ServerConfig holds all parameters for NewServer.
type ServerConfig struct {
	HeaderStore          headerStore
	ProofStore           *spv.ProofStore
	EnvelopeStore        *envelope.Store
	OverlayDir           *overlay.Directory
	Validator            *spv.Validator
	Broadcaster          *txrelay.Broadcaster
	GossipMgr            *gossip.Manager
	AuthToken            string
	RateLimit            int
	TrustProxy           bool
	TrustProxyHops       int
	MessageboxRateLimit  int
	MessageboxRateBurst  int
	PaymentSatoshis      int
	PayeeScriptHex       string
	AllowPassthrough     bool
	AllowSplit           bool
	AllowTokenGating     bool
	MaxAppPriceSats      int
	EndpointPrices       map[string]int // per-endpoint price overrides
	ARCClient            *txrelay.ARCClient
	HeaderStaleAfterSecs int
	Logger               *slog.Logger
	NodeName             string
	IdentityPub          string
	BondChecker          *bond.Checker
	P2PTxSource          content.TxSource
	P2PBlockSource       content.BlockTxSource
	HeaderLookup         func(int) string
	// TxFolder and Providers wire the content server's local transaction
	// folder and outside provider list (internal/txsource); nil (the
	// default) keeps content's original block-cache/P2P/WhatsOnChain-only
	// behavior exactly as it was before these fields existed.
	TxFolder         *txsource.FolderSource
	Providers        *txsource.Providers
	ExplorerOrigin   string // fallback content_origin for /explorer when catalog is empty
	PublicURL        string // HTTPS public URL for /app/ redirects (e.g. "https://anvil.sendbsv.com")
	HeaderSyncStatus func() headers.SyncStats
	// ServiceHealthFn returns this node's own service-process health as
	// "healthy" | "degraded" | "broken" | "" (unknown). Wired from main.go
	// using the diagnostics package. Used to surface service_health on
	// /mesh/status so wallet consumers can distinguish an upstream failure
	// from a local service-process meltdown. Returning "" omits the field.
	ServiceHealthFn func() string
	SPVProofSource  string
	Watcher         *mempool.Watcher
	ProofFetcher    beefFetcher
	MsgStore        *messaging.Store
	SigningKey      *ec.PrivateKey // node identity key for signing envelopes
	// Wallet enables canonical BRC-31 mutual auth for messagebox routes, so
	// each request is authenticated by the sender's own identity key — no
	// shared operator secret in public clients. Nil (mesh/wallet disabled)
	// keeps the legacy operator-token gate.
	Wallet  sdk.Interface
	DataDir string // the node's data_dir; holds the BRC-121 payment journal
	// CustomCapabilities are operator entries merged into the manifest.
	// They allow custom capability declarations without code changes.
	CustomCapabilities []map[string]interface{}
	MessagingPolicy    MessagingPolicy // see its doc comment
	CertificateGate    CertificateAdmission
}

// NewServer creates a new REST API server.
func NewServer(cfg ServerConfig) *Server {
	var rl *RateLimiter
	if cfg.RateLimit > 0 {
		// Same burst as NewRateLimiter (rate, min 10), plus the configured hops.
		rl = NewRateLimiterWithBurst(cfg.RateLimit, max(cfg.RateLimit, 10), cfg.TrustProxy, cfg.TrustProxyHops)
	}
	messageboxRateLimit := cfg.MessageboxRateLimit
	if messageboxRateLimit <= 0 {
		messageboxRateLimit = 20
	}
	messageboxRateBurst := cfg.MessageboxRateBurst
	if messageboxRateBurst <= 0 {
		messageboxRateBurst = 40
	}
	messageboxLimiter := NewRateLimiterWithBurst(
		messageboxRateLimit,
		messageboxRateBurst,
		cfg.TrustProxy,
		cfg.TrustProxyHops,
	)
	resolver := NewTopicMonetizationResolver(cfg.EnvelopeStore)
	pg := newServerPaymentGate(cfg, resolver)
	tg := NewTokenGate(resolver, cfg.AllowTokenGating)
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		headerStore:       cfg.HeaderStore,
		proofStore:        cfg.ProofStore,
		envelopeStore:     cfg.EnvelopeStore,
		overlayDir:        cfg.OverlayDir,
		validator:         cfg.Validator,
		broadcaster:       cfg.Broadcaster,
		gossipMgr:         cfg.GossipMgr,
		rateLimiter:       rl,
		messageboxLimiter: messageboxLimiter,
		paymentGate:       pg,
		tokenGate:         tg,
		logger:            logger,
		mux:               http.NewServeMux(),
		authToken:         cfg.AuthToken,
		nodeName:          cfg.NodeName,
		identityPub:       cfg.IdentityPub,
		bondChecker:       cfg.BondChecker,
		contentServer:     content.NewServer("", cfg.P2PTxSource, cfg.P2PBlockSource, cfg.HeaderLookup),
		explorerOrigin:    cfg.ExplorerOrigin,
		publicURL:         strings.TrimRight(cfg.PublicURL, "/"),
		meshTopicCache:    newTopicCache(10 * time.Second),
		headerSyncStatus:  cfg.HeaderSyncStatus,
		serviceHealthFn:   cfg.ServiceHealthFn,
		spvProofSource:    cfg.SPVProofSource,
		sseHub:            newEnvelopeHub(),
		msgHub:            newMessageHub(),
		watcher:           cfg.Watcher,
		proofFetcher:      cfg.ProofFetcher,
		proofRefreshes:    make(map[string]time.Time),
		proofRefreshSlots: make(chan struct{}, 32),
		msgStore:          cfg.MsgStore,
		signingKey:        cfg.SigningKey,
		customCaps:        cfg.CustomCapabilities,
		nodeWallet:        cfg.Wallet,
		messagingPolicy:   cfg.MessagingPolicy,
		certificateGate:   cfg.CertificateGate,
	}
	if s.nodeName == "" {
		s.nodeName = "anvil"
	}
	// Local tx folder / outside provider list (internal/txsource); nil
	// (SetTxFolder/SetProviders no-ops) keeps content's original
	// behavior exactly as it was before these fields existed.
	s.contentServer.SetTxFolder(cfg.TxFolder)
	s.contentServer.SetProviders(cfg.Providers)
	// Wire message store notifications to SSE hub.
	if s.msgStore != nil {
		s.msgStore.SetOnStoredMessage(s.NotifyMessage)
	}
	s.wirePrivateHomeRevocations()
	s.routes()
	return s
}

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
	}
}

// openRead wraps a handler with CORS, rate limiting, token gating, and x402
// payment gating — except for the operator's own bearer token, admitted free.
func (s *Server) openRead(next http.HandlerFunc) http.HandlerFunc {
	gated := next
	if s.paymentGate != nil {
		gated = s.paymentGate.Middleware(gated)
	}
	if s.tokenGate != nil {
		gated = s.tokenGate.Middleware(gated)
	}
	// The operator is never charged on a read route — admit a valid
	// operator token before the payment/token gate chain even runs, so it
	// can neither 402 nor 401 them. Matches authOrPay.
	h := func(w http.ResponseWriter, r *http.Request) {
		if s.isOperatorToken(r) {
			next(w, r)
			return
		}
		gated(w, r)
	}
	if s.rateLimiter != nil {
		h = s.rateLimiter.Middleware(h)
	}
	return cors(credentialDependentRead(h))
}

// openPublic mounts a handler as public infrastructure: CORS + rate limiting,
// but WITHOUT the x402 payment gate or token gate. Use for endpoints that must
// serve unauthenticated on every node regardless of the operator's monetization
// config. openRead would otherwise route these through the payment gate, whose
// priceForPath charges any non-/content//.well-known/ path at the node's
// priceSats — so on a node with PriceSats>0 an openRead endpoint answers an
// unauthenticated GET with a 402 challenge. The chaintracks SPV-header source
// (findHeaderHexForHeight/findHeaderHexForBlockHash/getPresentHeight) does
// unauthenticated browser GETs
// and must never see a 402/token challenge, so it uses this path instead.
func (s *Server) openPublic(next http.HandlerFunc) http.HandlerFunc {
	h := next
	if s.rateLimiter != nil {
		h = s.rateLimiter.Middleware(h)
	}
	return cors(h)
}

// cors adds permissive CORS headers to open read endpoints. The
// Access-Control-Allow-Headers list MUST cover every custom header any
// canonical or legacy overlay route receives, otherwise browser
// preflight rejects the real request before it reaches the handler.
// Per the canonical OpenAPI spec at
// ts-stack/specs/overlay/overlay-http.yaml the canonical custom
// headers are:
//
//   - x-topics (legacy + canonical /submit; "X-Topics" preserved for
//     backward compat with existing apps)
//   - x-includes-off-chain-values (canonical /submit, vector
//     overlay.submit.8 prefixed-body opt-in)
//   - x-aggregation (canonical /lookup, vector overlay.lookup.3
//     binary-aggregated response opt-in)
//
// The last two headers are required so callers migrating to canonical /submit + /lookup with those
// opt-ins would have failed CORS preflight even though the routes
// themselves were CORS-wrapped.
func cors(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-App-Token, X-Anvil-Auth, X402-Proof, X-Bsv-Payment, X-Topics, x-includes-off-chain-values, x-aggregation, X-BSV-Topic, X-Overlay-Cursor, x-bsv-beef, x-bsv-sender, x-bsv-nonce, x-bsv-time, x-bsv-vout")
		// Expose the /overlay/query readiness headers so browser callers can read
		// them (custom response headers are hidden from JS unless exposed).
		w.Header().Set("Access-Control-Expose-Headers", "X-Overlay-Gasp-Enabled, X-Overlay-Gasp-Initial-Sync-Done, X-Overlay-Gasp-Last-Sync-Unix, X-Overlay-Gasp-Interval-Secs, X-Overlay-Truncated, X-Overlay-Cursor, X-Overlay-Omitted, X-BEEF-Source, X-BEEF-Subject-Proven, x-bsv-sats, x-bsv-server")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next(w, r)
	}
}

// handleX402Discovery serves the /.well-known/x402 endpoint.
func (s *Server) handleX402Discovery(w http.ResponseWriter, r *http.Request) {
	priceFor := func(path string) int {
		if s.paymentGate != nil {
			return s.paymentGate.priceForPath(path)
		}
		return 0
	}
	gatedEndpoints := []map[string]interface{}{
		{
			"method":      "GET",
			"path":        "/status",
			"price":       priceFor("/status"),
			"description": "Node health, version, and current header height",
		},
		{
			"method":      "GET",
			"path":        "/stats",
			"price":       priceFor("/stats"),
			"description": "Extended node stats: envelope counts, active topics, mesh peers, overlay registrations",
		},
		{
			"method":      "GET",
			"path":        "/headers/tip",
			"price":       priceFor("/headers/tip"),
			"description": "Current BSV header chain tip with block hash",
		},
		{
			"method":      "GET",
			"path":        "/tx/{txid}/beef",
			"price":       priceFor("/tx/{txid}/beef"),
			"description": "SPV verification — returns transaction in BEEF format with merkle proof",
		},
		{
			"method":      "GET",
			"path":        "/data",
			"price":       priceFor("/data"),
			"description": "Query signed data envelopes by topic. Use ?topic=<name>&limit=<n>",
			"note":        "price may vary by topic monetization model",
		},
		{
			"method":      "GET",
			"path":        "/overlay/lookup",
			"price":       priceFor("/overlay/lookup"),
			"description": "Discover other nodes in the mesh via overlay registrations. Use ?topic=anvil:mainnet",
		},
		{
			"method":      "GET",
			"path":        "/mesh/status",
			"price":       0,
			"description": "Live mesh status: connected peers, active topics, data flow counters, uptime",
		},
		{
			"method":      "POST",
			"path":        "/broadcast",
			"price":       priceFor("/broadcast"),
			"description": "Submit a BEEF-validated transaction for ARC forwarding. Requires auth token OR x402 payment (authOrPay).",
			"note":        "POST; request body is binary BEEF. Returns derived status: propagated | queued | rejected | validated-only.",
		},
		{
			"method":      "GET",
			"path":        "/.well-known/anvil",
			"price":       0,
			"description": "Machine-readable manifest of this node's capabilities, payment options, and mesh info",
		},
		{
			"method":      "GET",
			"path":        "/content/{txid}_{vout}",
			"price":       0,
			"description": "Serve on-chain inscription content directly. Decentralized CDN — no GorillaPool dependency.",
		},
	}

	models := []string{"node_merchant"}
	if s.paymentGate != nil {
		if s.paymentGate.allowPassthrough {
			models = append(models, "passthrough")
		}
		if s.paymentGate.allowSplit {
			models = append(models, "split")
		}
	}
	if s.tokenGate != nil {
		models = append(models, "token")
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"version":         "0.1",
		"network":         "bsv-mainnet",
		"node":            s.nodeName,
		"settlement":      "BSV",
		"non_custodial":   true,
		"endpoints":       gatedEndpoints,
		"payment_models":  models,
		"payment_methods": s.paymentMethods(),
		"contact":         "https://x.com/SendBSV",
	})
}

// handleIdentity serves /.well-known/identity — node's public identity + bond status.
func (s *Server) handleIdentity(w http.ResponseWriter, r *http.Request) {
	result := map[string]interface{}{
		"node":    s.nodeName,
		"version": version.Version,
	}

	if s.identityPub != "" {
		result["identity_key"] = s.identityPub
	}

	if s.bondChecker != nil && s.bondChecker.Required() {
		result["bond"] = map[string]interface{}{
			"required": true,
			"min_sats": s.bondChecker.MinSats(),
		}
	} else {
		result["bond"] = map[string]interface{}{
			"required": false,
		}
	}

	writeJSON(w, http.StatusOK, result)
}

// handleX402Info serves /.well-known/x402-info — a combined machine-readable
// endpoint for AI agents. Merges identity, x402 discovery, and protocol spec
// into one response. Compatible with Calhooon x402 agent discovery format.
func (s *Server) handleX402Info(w http.ResponseWriter, r *http.Request) {
	// Accept header: return markdown for LLMs, JSON for machines
	accept := r.Header.Get("Accept")
	if accept == "text/markdown" || accept == "text/plain" {
		s.serveX402InfoMarkdown(w)
		return
	}

	priceFor := func(path string) int {
		if s.paymentGate != nil {
			return s.paymentGate.priceForPath(path)
		}
		return 0
	}

	endpoints := []map[string]interface{}{
		{"method": "GET", "path": "/status", "price": priceFor("/status"), "description": "Node health and header height"},
		{"method": "GET", "path": "/stats", "price": priceFor("/stats"), "description": "Extended stats: envelopes, peers, topics"},
		{"method": "GET", "path": "/data", "price": priceFor("/data"), "description": "Query signed data envelopes by topic"},
		{"method": "GET", "path": "/tx/{txid}/beef", "price": priceFor("/tx/{txid}/beef"), "description": "SPV proof in BEEF format"},
		{"method": "GET", "path": "/overlay/lookup", "price": priceFor("/overlay/lookup"), "description": "Discover mesh peers"},
		{"method": "POST", "path": "/broadcast", "price": priceFor("/broadcast"), "description": "Submit a BEEF tx for ARC forwarding (auth token OR x402)"},
	}

	result := map[string]interface{}{
		"version":   "0.1",
		"protocol":  "anvil-x402",
		"network":   "bsv-mainnet",
		"node":      s.nodeName,
		"endpoints": endpoints,
		"payment": map[string]interface{}{
			"settlement":    "BSV",
			"non_custodial": true,
			"methods":       s.paymentMethods(),
			"discovery":     "/.well-known/x402",
		},
		"authentication": map[string]interface{}{
			"method":         "BRC-31 mutual auth via auth.Peer",
			"key_derivation": "BRC-42",
		},
	}

	if s.identityPub != "" {
		result["identity_key"] = s.identityPub
	}

	if s.bondChecker != nil && s.bondChecker.Required() {
		result["bond"] = map[string]interface{}{
			"required": true,
			"min_sats": s.bondChecker.MinSats(),
		}
	}

	writeJSON(w, http.StatusOK, result)
}

// serveX402InfoMarkdown returns the protocol spec as markdown for LLM consumption.
func (s *Server) serveX402InfoMarkdown(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	md := `# Anvil Node x402 Protocol

## How to pay for data on this node

This node accepts HTTP 402 micropayments in Bitcoin SV (BSV).

### Discovery
` + "GET `/.well-known/x402`" + ` — returns endpoints with prices in satoshis.
` + "GET `/.well-known/x402-info`" + ` — this document (JSON with Accept: application/json).

### Payment Method: BRC-121
1. Discover pricing via ` + "`/.well-known/x402`" + `.
2. Receive 402 with ` + "`x-bsv-sats`" + ` (price) and ` + "`x-bsv-server`" + ` (node identity key) headers.
3. A BRC-42 wallet derives a one-time key from the node's identity key, pays it the price, and broadcasts the payment.
4. Resend the request with ` + "`x-bsv-nonce`" + `, ` + "`x-bsv-time`" + `, ` + "`x-bsv-beef`" + `, ` + "`x-bsv-sender`" + ` and ` + "`x-bsv-vout`" + `.
5. Node checks the payment against its own derivation, confirms the network accepted it, and returns the response with a receipt.
This pays only the node's own price. An app's passthrough or split price is paid with Direct Payment below instead.

### Payment Method: Direct Payment
1. Discover pricing via ` + "`/.well-known/x402`" + `.
2. Build a BSV transaction paying the node's payee script the required satoshis.
3. Send request with ` + "`X-Bsv-Payment`" + ` header containing the raw tx (hex or base64).
4. Node verifies outputs, broadcasts to ARC, returns response with receipt.

### Removed: X402-Proof Scheme
This node removed the deprecated X402-Proof scheme in v3.7.0 (the ` + "`X402-Challenge`" + ` and ` + "`X402-Proof`" + ` headers). An ` + "`X402-Proof`" + ` header is never verified and never pays. On its own it gets 402 ` + "`ERR_PROOF_PAYMENT_UNAVAILABLE`" + `, and a valid ` + "`X-Bsv-Payment`" + `, BRC-121 payment or tip credential sent with it is refused rather than accepted (BRC-121 gets 400 ` + "`ERR_BRC121_MIXED_METHODS`" + `). Send one payment method per request: BRC-121 or Direct Payment above.

### Authentication
BRC-31 mutual authentication via secp256k1 identity keys.
BRC-42 key derivation for payment address generation.

### Settlement
All payments settle on BSV mainnet. Non-custodial — funds go directly to payees.
No stablecoins. No payment channels. No facilitator servers.
`
	_, _ = w.Write([]byte(md))
}

// handleStorageQuoteStub returns a canonical-shaped error so the
// @bsv/sdk StorageUploader
// treats Anvil as an unavailable storage provider and continues with
// other configured hosts. We're not lying about being a storage host
// — we just return what the StorageUploader interprets as "this host
// doesn't have quotes right now," same shape `{status:"error"}` it
// expects per StorageUploader.ts:152.
//
// CORS headers are added by the `cors` wrapper at the route
// registration so cross-origin callers (wallet.sendbsv.com) get a
// clean preflight + response instead of the 404-without-headers
// failure that hit production 2026-05-26.
//
// Full canonical /quote + /upload implementation (real x402 pricing,
// retention semantics, BRC storage-host protocol) is a separate
// roadmap item.
func (s *Server) handleStorageQuoteStub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK) // canonical shape uses 200 + error in body, not HTTP 4xx
	_, _ = w.Write([]byte(`{"status":"error","message":"anvil-mesh does not implement canonical StorageUploader /quote yet; use POST /data for envelope upload or configure an actual storage host"}`))
}

// handleAnvilManifest serves /.well-known/anvil — a machine-readable manifest
// describing this node's identity, capabilities, and payment options.
// Designed for AI agent crawlers and discovery networks (e.g. Hyperspace Matrix).
func (s *Server) handleAnvilManifest(w http.ResponseWriter, r *http.Request) {
	tip := s.headerStore.Tip()

	// Build capabilities from live topics. This route carries no auth layer
	// at all (cors only) — PublicTopics (not Topics) so a private topic's
	// name/count never appears in a manifest any crawler can fetch.
	capabilities := []map[string]interface{}{}
	if s.envelopeStore != nil {
		for topic, count := range s.envelopeStore.PublicTopics() {
			cap := map[string]interface{}{
				"type":      "data-feed",
				"topic":     topic,
				"envelopes": count,
				"access":    "GET /data?topic=" + topic,
			}
			if s.paymentGate != nil && s.paymentGate.priceForPath("/data") > 0 {
				cap["payment"] = "HTTP-402"
			} else {
				cap["payment"] = "free"
			}
			capabilities = append(capabilities, cap)
		}
	}

	// Static capabilities always available
	capabilities = append(capabilities, map[string]interface{}{
		"type":        "spv-verification",
		"description": "Verify any BSV transaction with merkle proof against synced headers",
		"access":      "GET /tx/{txid}/beef",
		"payment":     "free",
	})
	capabilities = append(capabilities, map[string]interface{}{
		"type":        "header-chain",
		"description": "Full BSV header chain synced to tip",
		"height":      tip,
		"access":      "GET /headers/tip",
		"payment":     "free",
	})

	// Operator-declared custom capabilities (e.g. AVOS oracle relay).
	// Pass-through with no schema enforcement so operators can advertise
	// capabilities Anvil itself has no native awareness of.
	capabilities = append(capabilities, s.customCaps...)

	// Mesh info
	meshInfo := map[string]interface{}{
		"gossip":    "websocket",
		"discovery": "overlay-ship",
	}
	if s.gossipMgr != nil {
		meshInfo["peers"] = s.gossipMgr.PeerCount()
	}
	if s.overlayDir != nil {
		meshInfo["known_nodes"] = s.overlayDir.CountSHIP()
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"name":         s.nodeName,
		"protocol":     "anvil-mesh",
		"version":      version.Version,
		"network":      "bsv-mainnet",
		"capabilities": capabilities,
		"payment": map[string]interface{}{
			"standard":      "HTTP-402",
			"settlement":    "BSV",
			"non_custodial": true,
			"methods":       s.paymentMethods(),
			"discovery":     "/.well-known/x402",
		},
		"mesh":    meshInfo,
		"contact": "https://x.com/SendBSV",
		"source":  "https://github.com/BSVanon/Anvil",
	})
}

// authOrPay allows bearer auth, x402 payment, OR a valid signed envelope to
// access a write endpoint. Checked in order:
//  1. Bearer token (X-Anvil-Auth or Authorization header) — free for operator
//  2. x402 payment gate — if configured
//  3. Signed envelope — body is parsed, signature validated; proves key ownership
//     and the inscription cost is the natural spam filter
func (s *Server) authOrPay(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Handle CORS preflight for authOrPay endpoints
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-App-Token, X-Anvil-Auth, X402-Proof, X-Bsv-Payment, x-bsv-beef, x-bsv-sender, x-bsv-nonce, x-bsv-time, x-bsv-vout")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Operator bearer token, constant-time — same helper isAuthed and
		// openRead use (auth.go).
		if s.isOperatorToken(r) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			next(w, r)
			return
		}

		// If no valid auth token, try x402 payment
		if s.paymentGate != nil {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			s.paymentGate.Middleware(next)(w, r)
			return
		}

		// Final fallback: a signed envelope proves key ownership, while the inscription
		// cost (real sats) is the natural spam filter. Ingest() will still
		// fully validate the envelope before accepting it.
		ticket, body, ok := readSignedEnvelopeBody(w, r)
		if !ok {
			return
		}
		defer ticket.Close()
		if len(body) > 0 {
			env, parseErr := envelope.UnmarshalEnvelope(body)
			if parseErr == nil && env.Signature != "" && env.Pubkey != "" {
				if valErr := env.Validate(); valErr == nil {
					// Valid signed envelope — replay body for handler
					replayRequestBody(r, body)
					w.Header().Set("Access-Control-Allow-Origin", "*")
					next(w, r)
					return
				}
			}
			// Signature check failed — replay body so error handler can read it
			replayRequestBody(r, body)
		}

		w.Header().Set("Access-Control-Allow-Origin", "*")
		writeError(w, http.StatusUnauthorized, "unauthorized — provide auth token, x402 payment, or signed envelope")
	}
}

// authOrPayBinary is authOrPay for endpoints whose request body is binary
// (e.g. /broadcast accepts raw BEEF). Differences from authOrPay:
//  1. No signed-envelope fallback — its credential read would corrupt a large BEEF body.
//  2. x402 delegation requires a positive price for the endpoint. A zero-
//     priced endpoint on a payment-gate-configured node would otherwise
//     pass through unauthenticated via resolvePayees' "no payees = free"
//     fall-through (payment_resolve.go). For binary write endpoints like
//     /broadcast this would be a high-severity auth bypass — callers could
//     relay arbitrary transactions without credentials.
//  3. When neither auth nor payment is configured on the node, returns 403
//     ("endpoint disabled") rather than 401 — consistent with the prior
//     requireAuth behavior and more accurate (server-side config issue, not
//     a caller credential issue).
func (s *Server) authOrPayBinary(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// CORS preflight
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-App-Token, X-Anvil-Auth, X402-Proof, X-Bsv-Payment, x-bsv-beef, x-bsv-sender, x-bsv-nonce, x-bsv-time, x-bsv-vout")
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// 1. Bearer token, constant-time — same helper isAuthed and openRead use.
		if s.isOperatorToken(r) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			next(w, r)
			return
		}

		// 2. x402 payment — ONLY if this endpoint has a positive price.
		// If the operator hasn't set a broadcast price, x402 isn't a valid
		// alternative credential and we must fall through to the
		// auth-required branch below (rather than delegate to the payment
		// gate, which would pass through free for a zero-priced endpoint).
		if s.paymentGate != nil && s.paymentGate.priceForPath(r.URL.Path) > 0 {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			s.paymentGate.Middleware(next)(w, r)
			return
		}

		// 3. Endpoint disabled — neither auth nor effective payment configured
		if s.authToken == "" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			writeError(w, http.StatusForbidden, "no auth token configured")
			return
		}

		// 4. Auth token configured but caller didn't supply valid one
		w.Header().Set("Access-Control-Allow-Origin", "*")
		writeError(w, http.StatusUnauthorized, "unauthorized — provide auth token or x402 payment")
	}
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Trust boundary: strip any client-supplied X-Anvil-Authed. Nothing in
		// this codebase sets or reads it as a signal anymore — the operator
		// token is re-checked directly on every request (isOperatorToken,
		// auth.go), and a validated app token or verified payment is carried
		// as an unexported request-context value a client cannot set at all
		// (app_token_context.go, paid_context.go). Stripped here as defense
		// in depth only.
		r.Header.Del("X-Anvil-Authed")
		serveAndAbandonUnread(s.mux, w, r)
	})
}

// NotifyEnvelope pushes an envelope to all SSE subscribers on its topic.
// Called by the gossip onEnvelope callback for mesh-received envelopes.
func (s *Server) NotifyEnvelope(env *envelope.Envelope) {
	s.sseHub.notify(env)
}

// NotifyMessage pushes a message to SSE subscribers on its recipient+messageBox.
// Called by the message store for local sends and mesh deliveries.
func (s *Server) NotifyMessage(msg *messaging.StoredMessage) {
	s.msgHub.notifyStored(msg)
}
func (s *Server) Mux() *http.ServeMux { return s.mux }

func (s *Server) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(next)
}

// RegisterHealthCheck adds a subsystem health probe that is evaluated on
// every /status request. The check function returns a warning string if
// the subsystem is degraded, or "" if healthy.
func (s *Server) RegisterHealthCheck(name string, check func() string) {
	s.healthChecks = append(s.healthChecks, HealthCheck{Name: name, Check: check})
}

// CorsWrap adds CORS headers to a handler. Exported for use by overlay engine.
func (s *Server) CorsWrap(next http.HandlerFunc) http.HandlerFunc {
	return cors(next)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
