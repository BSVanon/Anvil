package api

import (
	"cmp"
	"context"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/bond"
	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/BSVanon/Anvil/internal/txrelay"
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

type contextualTxStatusFetcher interface {
	TxStatusContext(context.Context, string) (*spv.TxStatusResult, error)
}

// Server is the Anvil REST API server.
type Server struct {
	headerStore          headerStore
	proofStore           *spv.ProofStore
	envelopeStore        *envelope.Store
	overlayDir           *overlay.Directory
	validator            *spv.Validator
	broadcaster          *txrelay.Broadcaster
	gossipMgr            *gossip.Manager
	forwardOverride      messageForwarder
	publicationPolicy    gossip.PublicationPolicy
	rateLimiter          *RateLimiter
	messageboxLimiter    *RateLimiter
	messageCopyLimiter   *RateLimiter
	backupHomeOwners     *backupHomeOwnerAllowance
	paymentGate          *PaymentGate
	paidResults          *paidResultStore
	paymentOff           string // why configured node charges take no payment (payment_earnings_guard.go)
	tokenGate            *TokenGate
	logger               *slog.Logger
	mux                  *http.ServeMux
	paidRoutePatterns    []string
	sidecars             *sidecar.Registry
	sidecarBRC31         http.Handler // auth=brc31 side-cars' BRC-31 chain (sidecar_brc31.go), nil without a node wallet
	authToken            string
	nodeName             string
	identityPub          string
	bondChecker          *bond.Checker
	bondMinSats          int
	contentServer        *content.Server
	contentDirectory     *gateway.ContentDirectory
	siteMapIndexResolver siteMapIndexResolver
	siteMapIndexTimeout  time.Duration
	explorerOrigin       string
	explorerPublisher    string
	appPublishers        map[string]string
	contact              string
	publicURL            string // HTTPS public URL — used for /app/ redirects so wallet connections work
	isolatedHost         string // validated lowercase parent host; empty disables content isolation
	gatewayAPIIPs        gateway.APIIPSet
	meshTopicCache       *topicCache
	headerSyncStatus     func() headers.SyncStats
	traffic              TrafficConfig // traffic counters on /stats and /admin/node (traffic.go)
	serviceHealthFn      func() string
	spvProofSource       string
	sseHub               *envelopeHub
	msgHub               *messageHub
	watcher              *mempool.Watcher
	sidecarWatch         sidecarWatches // addresses side-cars added with the watch scope
	proofFetcher         beefFetcher
	proofRefreshMu       sync.Mutex
	proofRefreshes       map[string]time.Time
	proofRefreshSlots    chan struct{}
	msgStore             *messaging.Store
	signingKey           *ec.PrivateKey // node identity key for signing envelopes
	healthChecks         []HealthCheck  // registered subsystem health checks
	customCaps           []map[string]interface{}
	nodeWallet           sdk.Interface // go-sdk wallet for canonical BRC-31 messagebox auth (nil if mesh/wallet disabled)
	earningsWithdrawer   EarningsWithdrawer
	walletDepositor      WalletDepositor
	msgSessions          *sessionTokenStore // 2a: per-identity SSE session tokens minted from a BRC-31 handshake
	messageboxBRC31      bool               // true when messagebox routes are served behind canonical BRC-31 mutual auth
	brc31BodyGuard       *routeguard.Guard  // nil uses routeguard.Default; tests may inject a smaller guard
	brc31Mux             *http.ServeMux
	brc31BodyPatterns    map[string]struct{}     // method patterns recorded while building the authenticated sub-mux
	brc31Sessions        *brc31SessionManager    // shared middleware sessions used to identify certificate-pending requests
	brc31PaidAuth        brc31AuthFactory        // optional mutual auth on routes that may charge
	brc31Waits           *brc31WaitAdmission     // dedicated admission for certificate-pending requests
	brc31WaitTimeout     time.Duration           // bounded middleware certificate-exchange wait
	brc31PendingTTL      time.Duration           // lifetime of a certificate-pending session
	brc31MaxSessions     int                     // total BRC-31 session bound
	brc31MaxPerSource    int                     // BRC-31 session bound for one initial request source
	brc31MaxPerIdentity  int                     // BRC-31 session bound for one claimed identity
	gatewayStatsFn       func() map[string]int64 // optional: merged into GET /stats under "gateway" — see SetGatewayStats
	gatewayScopeReporter siteScopeReporter
	scopeReportWait      time.Duration
	messagingPolicy      MessagingPolicy // see MessagingPolicy's doc comment
	certificateGate      CertificateAdmission
	paymentCertificates  *paymentCertificatePolicy
	tracking             trackingSlot     // POST /broadcast's tip credential; see SetTipCredential
	spendWatch           spendWatchStatus // GET /status's spend_watch; see SetSpendWatchStatus
	spentChecker         spentChecker
	spentLimiter         *spentRouteLimiter
	spentTimeout         time.Duration
	sseHeartbeat         time.Duration
	proofRefreshInterval time.Duration
	admin                *adminState
	adminMux             *http.ServeMux
	memberGASP           MemberGASPConfig
	queues               queueSlot          // capability queues; see SetQueues
	push                 pushSlot           // web push; see SetPush
	relay                relaySlot          // owner relay; see SetRelay
	relayAcl             identityAccessSlot // relay.allow; see SetRelayAccess
	ohttp                ohttpSlot          // RFC 9458 gateway; see SetOHTTP
	ohttpMaxRequest      int
	ohttpMaxResponse     int
	ohttpInFlight        chan struct{}
	ohttpSharedFactor    int
	ohttpDeadline        time.Duration
	storage              storageSlot        // storage host; see SetStorage
	storageAcl           identityAccessSlot // storage.allow; see SetStorageAccess
	storageSubmit        storage.SubmitAdvert
	storageUnlisted      bool   // see ServerConfig.StorageUnlisted
	beforeStorageCharge  func() // test seam: after payment settles, before its callback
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
	certificateWait := cfg.BRC31CertificateWait
	if certificateWait <= 0 {
		certificateWait = 10 * time.Second
	}
	pendingSessionTTL := cfg.BRC31PendingSessionTTL
	if pendingSessionTTL <= 0 {
		pendingSessionTTL = defaultBRC31PendingSessionTTL
	}
	maxSessions := cfg.BRC31MaxSessions
	if maxSessions <= 0 {
		maxSessions = defaultBRC31MaxSessions
	}
	maxSessionsPerSource := cfg.BRC31MaxPerSource
	if maxSessionsPerSource <= 0 {
		maxSessionsPerSource = brc31DefaultPerSource(maxSessions)
	}
	maxSessionsPerSource = min(maxSessionsPerSource, maxSessions)
	maxSessionsPerIdentity := min(maxSessions, cmp.Or(cfg.BRC31MaxPerIdentity, brc31DefaultPerIdentity(maxSessions)))
	publicationPolicy, bindPublicationPolicy := serverPublicationPolicy(cfg)
	resolver := newTopicMonetizationResolver(cfg.EnvelopeStore, publicationPolicy)
	pg := newServerPaymentGateWithIssueLimiter(cfg, resolver, rl)
	tg := NewTokenGate(resolver, cfg.AllowTokenGating, cfg.Logger)
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	contentServer := content.NewServer("", cfg.P2PTxSource, cfg.P2PBlockSource, cfg.HeaderLookup)
	contentDirectory := gateway.NewContentDirectory(contentServer)
	if cfg.ContentCacheMaxBytes != nil {
		contentServer.SetCacheMaxBytes(*cfg.ContentCacheMaxBytes)
	}
	contentServer.SetOperationalPolicy(cfg.ContentCacheTTL, cfg.ContentFetchTimeout)
	sseHeartbeat := cfg.SSEHeartbeat
	if sseHeartbeat <= 0 {
		sseHeartbeat = sseHeartbeatInterval
	}
	proofRefresh := cfg.ProofRefreshInterval
	if proofRefresh <= 0 {
		proofRefresh = proofRefreshInterval
	}
	s := &Server{
		headerStore:          cfg.HeaderStore,
		proofStore:           cfg.ProofStore,
		envelopeStore:        cfg.EnvelopeStore,
		overlayDir:           cfg.OverlayDir,
		validator:            cfg.Validator,
		broadcaster:          cfg.Broadcaster,
		gossipMgr:            cfg.GossipMgr,
		publicationPolicy:    publicationPolicy,
		rateLimiter:          rl,
		messageboxLimiter:    messageboxLimiter,
		messageCopyLimiter:   NewRateLimiterWithBurst(messageCopyRate, messageCopyBurst, cfg.TrustProxy, cfg.TrustProxyHops),
		brc31Waits:           newBRC31WaitAdmission(cfg.TrustProxy, cfg.TrustProxyHops),
		brc31WaitTimeout:     certificateWait,
		brc31PendingTTL:      pendingSessionTTL,
		brc31MaxSessions:     maxSessions,
		brc31MaxPerSource:    maxSessionsPerSource,
		brc31MaxPerIdentity:  maxSessionsPerIdentity,
		paymentGate:          pg,
		paidResults:          openPaidResults(cfg.DataDir, logger),
		paymentOff:           serverPaymentOff(cfg),
		tokenGate:            tg,
		logger:               logger,
		mux:                  http.NewServeMux(),
		authToken:            cfg.AuthToken,
		nodeName:             cfg.NodeName,
		identityPub:          cfg.IdentityPub,
		bondChecker:          cfg.BondChecker,
		bondMinSats:          cfg.Earnings.BondMinSats,
		contentServer:        contentServer,
		contentDirectory:     contentDirectory,
		explorerOrigin:       cfg.ExplorerOrigin,
		explorerPublisher:    cfg.ExplorerPublisher,
		appPublishers:        cfg.AppPublishers,
		contact:              cfg.Contact,
		publicURL:            strings.TrimRight(cfg.PublicURL, "/"),
		isolatedHost:         cfg.IsolatedHost,
		gatewayAPIIPs:        gateway.NewAPIIPSet(cfg.GatewayAPIIPs),
		meshTopicCache:       newTopicCache(10 * time.Second),
		headerSyncStatus:     cfg.HeaderSyncStatus,
		traffic:              cfg.Traffic,
		serviceHealthFn:      cfg.ServiceHealthFn,
		spvProofSource:       cfg.SPVProofSource,
		sseHub:               newEnvelopeHub(),
		msgHub:               newMessageHub(),
		watcher:              cfg.Watcher,
		proofFetcher:         cfg.ProofFetcher,
		proofRefreshes:       make(map[string]time.Time),
		proofRefreshSlots:    make(chan struct{}, 32),
		msgStore:             cfg.MsgStore,
		signingKey:           cfg.SigningKey,
		customCaps:           cfg.CustomCapabilities,
		nodeWallet:           cfg.Wallet,
		earningsWithdrawer:   cfg.Earnings.Withdrawer,
		walletDepositor:      cfg.Earnings.Depositor,
		messagingPolicy:      cfg.MessagingPolicy,
		certificateGate:      cfg.CertificateGate,
		spentChecker:         cfg.SpentChecker,
		spentTimeout:         defaultSpentHandlerTimeout,
		sseHeartbeat:         sseHeartbeat,
		proofRefreshInterval: proofRefresh,
		memberGASP:           cfg.MemberGASP.normalized(),
		admin:                newAdminState(cfg.Admin, cfg.TrustProxy),
		storageSubmit:        cfg.StorageSubmit,
		storageUnlisted:      cfg.StorageUnlisted,
	}
	s.bindBackupHomeOwnerAllowance(cfg)
	bindPublicationPolicy(s)
	s.adminMux = s.buildAdminMux()
	if cfg.SpentChecker != nil {
		s.spentLimiter = newSpentRouteLimiter(cfg.SpentRatePerMin, cfg.TrustProxy, cfg.TrustProxyHops)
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
	if s.gossipMgr != nil {
		s.gossipMgr.SetPresencePurgeHook(s.meshTopicCache.invalidate)
	}
	s.bindPaymentCertificates()
	if s.paymentGate != nil {
		s.paymentGate.offerChecks = s
	}
	if s.nodeWallet != nil {
		s.initPaidBRC31Auth()
	}
	s.routes()
	s.paidResults.start()
	return s
}

func (s *Server) Handler() http.Handler {
	// A preflight is answered inside serveAndAbandonUnread like any other
	// request, so one that declares a body it never sends is still closed.
	routes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.serveSidecar(w, r) || s.serveCORSPreflight(w, r) {
			return
		}
		s.mux.ServeHTTP(w, r)
	})
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Trust boundary: strip any client-supplied X-Anvil-Authed. Nothing in
		// this codebase sets or reads it as a signal anymore — the operator
		// token is re-checked directly on every request (isOperatorToken,
		// auth.go), and a validated app token or verified payment is carried
		// as an unexported request-context value a client cannot set at all
		// (app_token_context.go, paid_context.go). Stripped here as defense
		// in depth only.
		r.Header.Del("X-Anvil-Authed")
		stripSidecarHeaders(r.Header)
		serveAndAbandonUnread(routes, w, r)
	})
	return ipHostSandbox(s.contentIsolationHandler(base), s.gatewayAPIIPs)
}
