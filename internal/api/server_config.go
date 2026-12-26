package api

import (
	"log/slog"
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
	"github.com/BSVanon/Anvil/internal/storage"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// EarningsServerConfig keeps earnings-specific API wiring out of server.go.
type EarningsServerConfig struct {
	LegacyFixedPayee bool
	PaymentScripts   *anvilwallet.PaymentScriptStore
	Withdrawer       EarningsWithdrawer
	Depositor        WalletDepositor
	BondMinSats      int
	// PaymentOff names why configured node charges take no payment, for
	// example a node wallet that failed to start (payment_earnings_guard.go).
	PaymentOff string
}

// ServerConfig holds all parameters for NewServer.
type ServerConfig struct {
	HeaderStore            headerStore
	ProofStore             *spv.ProofStore
	EnvelopeStore          *envelope.Store
	OverlayDir             *overlay.Directory
	Validator              *spv.Validator
	Broadcaster            *txrelay.Broadcaster
	GossipMgr              *gossip.Manager
	PublicationPolicy      gossip.PublicationPolicy
	AuthToken              string
	RateLimit              int
	TrustProxy             bool
	TrustProxyHops         int
	MessageboxRateLimit    int
	MessageboxRateBurst    int
	BRC31CertificateWait   time.Duration
	BRC31PendingSessionTTL time.Duration
	BRC31MaxSessions       int
	BRC31MaxPerSource      int
	BRC31MaxPerIdentity    int
	PaymentSatoshis        int
	PayeeScriptHex         string
	Earnings               EarningsServerConfig
	AllowPassthrough       bool
	AllowSplit             bool
	AllowTokenGating       bool
	MaxAppPriceSats        int
	EndpointPrices         map[string]int // per-endpoint price overrides
	ARCClient              *txrelay.ARCClient
	HeaderStaleAfterSecs   int
	Logger                 *slog.Logger
	NodeName               string
	IdentityPub            string
	BondChecker            *bond.Checker
	P2PTxSource            content.TxSource
	P2PBlockSource         content.BlockTxSource
	HeaderLookup           func(int) string
	// TxFolder and Providers wire the content server's local transaction
	// folder and outside provider list (internal/txsource); nil (the
	// default) keeps content's original block-cache/P2P/WhatsOnChain-only
	// behavior exactly as it was before these fields existed.
	TxFolder             *txsource.FolderSource
	Providers            *txsource.Providers
	ContentCacheMaxBytes *int64
	ContentCacheTTL      time.Duration
	ContentFetchTimeout  time.Duration
	SSEHeartbeat         time.Duration
	ProofRefreshInterval time.Duration
	ExplorerOrigin       string // fallback content_origin for /explorer when catalog is empty
	ExplorerPublisher    string
	AppPublishers        map[string]string
	Contact              string   // optional public contact for discovery documents
	PublicURL            string   // HTTPS public URL for /app/ redirects (e.g. "https://node.example.com")
	IsolatedHost         string   // parent host for opt-in per-app content origins
	GatewayAPIIPs        []string // canonical public IP hosts for gateway content sandboxing
	HeaderSyncStatus     func() headers.SyncStats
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
	DataDir string // the node's data_dir; holds payment journals and direct-payment replay records
	Traffic TrafficConfig
	// CustomCapabilities are operator entries merged into the manifest.
	// They allow custom capability declarations without code changes.
	CustomCapabilities []map[string]interface{}
	MessagingPolicy    MessagingPolicy // see its doc comment
	CertificateGate    CertificateAdmission
	SpentChecker       spentChecker
	SpentRatePerMin    int
	MemberGASP         MemberGASPConfig
	Admin              AdminConfig
	StorageSubmit      storage.SubmitAdvert
	// StorageUnlisted is set when this node does not list its stored files:
	// it stores and serves them with no new UHRP advert (storage.Store
	// SetListing). The zero value lists, as before.
	StorageUnlisted bool
}
