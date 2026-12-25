package gossip

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/bond"
	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

const maxCatchUpRounds = 5 // max pagination rounds per topic on reconnect

func cfgRatePerSec(v float64) float64 {
	if v > 0 {
		return v
	}
	return 30 // default: 30 envelopes/second per peer
}

func cfgRateBurst(v int) int {
	if v > 0 {
		return v
	}
	return 100 // default: burst 100
}

func cfgMaxPeers(v int) int {
	if v > 0 {
		return v
	}
	return defaultMaxPeers // default: 64 — see mesh_cap.go for the reasoning
}

// Manager wraps go-sdk auth.Peer instances for mesh communication.
// Each connected mesh peer is an authenticated session via auth.Peer.
// The auth layer handles identity verification and transport;
// this manager handles message routing and topic-scoped forwarding.
// This is the Go port of relay-federation's data-relay.js, using
// canonical go-sdk auth.Peer instead of bespoke WebSocket handshake.
type Manager struct {
	envelopeFilter     EnvelopeFilter
	envelopeReconnects envelopeReconnects
	mu                 sync.RWMutex
	wallet             wallet.Interface
	store              *envelope.Store
	logger             *slog.Logger

	// peers maps identity pubkey hex -> connected peer
	peers map[string]*MeshPeer

	// interests maps peer pubkey hex -> topic prefixes they declared
	interests map[string][]string

	// our topic interest prefixes (announced to peers on connect)
	localInterests []string

	// dedup: envelope hashes we've already seen
	seen    map[string]struct{}
	msgSeen map[string]struct{}
	seenMu  sync.Mutex
	maxSeen int
	// seenOwners maps a msgSeen entry to the in-flight forward that set it (guarded by seenMu).
	seenOwners map[string]*forwardSeenOwner

	// callback for new envelopes from the mesh
	onEnvelope           func(*envelope.Envelope)
	establishHook        func(*MeshPeer)                                      // test-only synchronization point after authentication
	applicationWriteHook func(identity string, path sendPath, payload []byte) // test-only observation at the central writer
	homeAckProbeHook     func()                                               // test-only point after the acknowledgement probe of a co-home with no HomeStatus yet

	// overlay directory for SHIP gossip (nil = SHIP sync disabled)
	overlayDir        OverlayDirectory
	shipForwardWindow time.Duration
	shipForwardMu     sync.Mutex
	shipForwarded     map[string]time.Time

	// bond checker (nil = no bond required)
	bondChecker *bond.Checker

	// allowlist enforces closed mesh admission.
	allowlist *peerAllowlist
	classes   *classPolicy
	unlisted  bool
	network   chainnet.Network // the BSV network this node runs on (network_gate.go)
	// networkProofWait, skipConnectHold and afterProofCheck are test seams
	// (network_gate.go): the network-proof deadline when not zero, no
	// connect-time hold, and a call between the deadline's check and its close.
	networkProofWait time.Duration
	skipConnectHold  bool
	afterProofCheck  func()

	knownUnlistedMu    sync.Mutex
	knownUnlisted      map[string]time.Time
	knownUnlistedOrder []knownUnlistedEntry
	knownUnlistedNow   func() time.Time
	presenceMu         sync.RWMutex
	presencePurgeMu    sync.RWMutex
	presencePurgeHook  func()

	// per-peer gossip rate limiting (loose defaults: 30/s burst 100)
	peerRates     map[string]*peerRate
	peerRateMu    sync.Mutex
	homeRates     map[string]*homeControlRate
	homeRateMu    sync.Mutex
	homeNodeRate  homeControlBucket
	homeNodeBytes homeControlBucket
	homeRateNow   func() time.Time
	// per-peer SHIP sync rate limiting — separate from peerRates, see
	// ship_rate.go for sizing.
	shipRates  map[string]*shipSyncRate
	shipRateMu sync.Mutex

	// unstoredRelay budgets relays of forwards this node could not store.
	unstoredRelay unstoredRelayBucket
	ratePerSec    float64
	rateBurst     int

	slashTracker         *slashTracker
	slashWarningsDropped atomic.Int64

	// topics to request catch-up for on peer connect
	catchUpTopics    []string
	catchUpRounds    map[string]int // tracks pagination rounds per peer/topic key
	classCatchUp     map[string]struct{}
	catchUpCursorKey [32]byte

	// local pubkeys used for SHIP re-announce filtering
	localPubkeys map[string]struct{}
	connLog      *ConnectionLog

	// TX relay
	txMempool    Mempool      // nil = TX relay disabled
	onTxCallback OnTxCallback // called when new tx received via mesh

	// Point-to-point messaging (BRC-33)
	msgStore    *messaging.Store // nil = messaging forwarding disabled
	capboxStore *capbox.Store    // nil = queue/feed named-home copies disabled
	identityKey *ec.PrivateKey   // node identity key for signing messages

	// onACMEChallengeHook receives a decoded MsgACMEChallenge (the
	// gateway's replicated ACME challenge cache). nil (gateway mode off,
	// or not wired up yet) means the message is decoded then dropped — see
	// acme_relay.go.
	onACMEChallengeHook func(senderPKHex, key string, value []byte, expires time.Time)
	// messagingPolicy holds immutable snapshots of the Home Rule,
	// forward_copy_ttl and forward_peers configuration
	// (handlers_msg_policy.go). A nil pointer reproduces today's behaviour
	// exactly.
	messagingPolicy    atomic.Pointer[MessagingPolicy]
	messagingPolicyMu  sync.Mutex
	homePeerMu         sync.RWMutex
	backupHomePeers    map[string]struct{}
	homeOwed           map[string]map[string]time.Time
	homeHeldUntil      map[string]time.Time
	homePeerNow        func() time.Time
	homeOwnerAllowance homeOwnerAllowance
	homeWorkerMu       sync.Mutex
	homeWorkers        map[string]*homeCatchUpWorker
	homeWorkerWG       sync.WaitGroup
	homeCopyAck        homeCopyAckState
	lifecycleCtx       context.Context
	lifecycleCancel    context.CancelFunc
	stopOnce           sync.Once

	// Demand tracking: topic → subscriber/query count (local node).
	// Updated by SSE hub and query handlers. Gossiped in heartbeat.
	demandMu  sync.RWMutex
	demandMap map[string]int

	// activity counters (lock-free atomics — safe to increment under RLock)
	envsReceived atomic.Int64
	envsSent     atomic.Int64
	shipReceived atomic.Int64
	startedAt    time.Time
	watch        *peerWatch // operator-watched peer silence; nil when off

	// mesh health counters for GET /stats (lock-free atomics, cumulative
	// since boot — see status.go). dedupEvictions covers both seen and
	// msgSeen; duplicateArrivals covers every "already seen" discard
	// (envelope, message forward, slash warning); catchupTruncated counts
	// catch-up sequences cut off at maxCatchUpRounds while more remained.
	dedupEvictions    atomic.Int64
	duplicateArrivals atomic.Int64
	catchupTruncated  atomic.Int64
	sendDropped       atomic.Int64
	shipSyncDropped   atomic.Int64

	// unauthConns counts inbound MeshHandler connections currently open
	// that have not yet reached MarkAuthorized (see reserveUnauthConn).
	unauthConns atomic.Int32

	// Every socket gets a process-unique key. Endpoints are not unique: two
	// configured URLs can resolve to the same node, and reciprocal seed dials
	// deliberately create two sockets until duplicate resolution runs.
	connSeq       atomic.Uint64
	localIdentity string
	pex           *peerExchangeState
	transports    managerTransportState

	// maxPeers bounds authenticated, non-exempt mesh peers (see mesh_cap.go).
	// capRefusals counts admissions refused solely because of that cap.
	maxPeers    int
	capRefusals atomic.Int64

	// Duplicate convergence is enabled per remote identity only after that
	// peer advertises exact-connection removal support. Keeping this state
	// scoped to the current live connections makes rolling upgrades safe even
	// if a node later rolls back while retaining its identity key.
	duplicateSafePeers map[string]struct{}
	seedProof          seedProofs
	identityRemovalSeq map[string]identityRemoval
	identityRemovalAge *identityRemovalOrder
	// disableDuplicateConvergence emulates a peer predating capability
	// negotiation in real-transport compatibility coverage.
	disableDuplicateConvergence bool

	census censusState
}

// OverlayDirectory is the interface for SHIP registration storage.
// Satisfied by overlay.Directory. Uses callback pattern to avoid
// shared type definitions across packages.
type OverlayDirectory interface {
	// ForEachSHIP calls fn for every SHIP registration. Stop iteration by returning false.
	ForEachSHIP(fn func(identity, domain, nodeName, version, topic string) bool)
	// AddSHIPPeerFromGossip stores a SHIP peer received from a trusted mesh peer.
	AddSHIPPeerFromGossip(identity, domain, nodeName, version, topic string) error
	// RemoveSHIPPeerByIdentity removes all SHIP registrations for a given identity.
	RemoveSHIPPeerByIdentity(identity string)
}

// MeshPeer represents a single authenticated mesh connection.
type MeshPeer struct {
	Peer             *auth.Peer
	IdentityPK       *ec.PublicKey
	Endpoint         string
	Direction        string
	BondSats         int          // verified bond amount in satoshis (0 = not checked)
	Version          string       // remote node version (from SHIP sync)
	ConnectedAt      time.Time    // when this peer connected
	origKey          string       // process-unique connection key (stable across identity re-keying)
	connectionID     uint64       // process-unique creation sequence for identity-removal barriers
	closeFunc        func() error // closes the underlying transport connection
	transport        *ServerWSTransport
	exchange         bool         // opened by the peer-exchange dial loop
	seed             bool         // opened from a configured [mesh] seeds entry
	expectedIdentity string       // identity advertised for an exchange dial
	unlisted         bool         // remote interest announcement requested privacy
	lastFrameAt      atomic.Int64 // Unix nanoseconds; updated by the receive loop
	heldConnectSends func()       // testnet: the connect-time sends held until the peer's interest frame passes; guarded by Manager.mu
	proofTimer       *time.Timer  // testnet: closes the peer if its interest frame never passes the gate; guarded by Manager.mu

	// bondChecked and admitted are guarded by Manager.mu. admitted is the
	// application gate: identity binding, duplicate selection, allowlist, and
	// bond verification have all succeeded for this exact socket.
	bondChecked                                      bool
	admitted                                         bool
	closed                                           bool
	closeReason                                      string
	privateHomeVersion                               int
	privateHomeCatchUpStarted, privateHomeStatusOwed bool // status owed: see homeCopyTargets
	appliedHomeClaims                                map[string]int64
	appliedHomeFloors                                map[string]envelope.EgressFloor
	admissionMu                                      sync.Mutex
}

// ManagerConfig holds configuration for the gossip manager.
// NewManager creates a gossip manager backed by go-sdk auth.Peer.
func NewManager(cfg ManagerConfig) *Manager {
	maxSeen := cfg.MaxSeen
	if maxSeen <= 0 {
		maxSeen = 10000
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	m := &Manager{
		wallet:             cfg.Wallet,
		store:              cfg.Store,
		envelopeFilter:     cfg.EnvelopeFilter,
		logger:             logger,
		peers:              make(map[string]*MeshPeer),
		interests:          make(map[string][]string),
		localInterests:     cfg.LocalInterests,
		seen:               make(map[string]struct{}),
		msgSeen:            make(map[string]struct{}),
		maxSeen:            maxSeen,
		onEnvelope:         cfg.OnEnvelope,
		overlayDir:         cfg.OverlayDir,
		shipForwardWindow:  defaultSHIPForwardWindow,
		shipForwarded:      make(map[string]time.Time),
		bondChecker:        cfg.BondChecker,
		classes:            newClassPolicy(cfg.Classes),
		unlisted:           cfg.Unlisted,
		network:            normalizeNetwork(cfg.Network),
		peerRates:          make(map[string]*peerRate),
		homeRates:          make(map[string]*homeControlRate),
		shipRates:          make(map[string]*shipSyncRate),
		ratePerSec:         cfgRatePerSec(cfg.RatePerSec),
		rateBurst:          cfgRateBurst(cfg.RateBurst),
		slashTracker:       newSlashTracker(),
		localPubkeys:       make(map[string]struct{}),
		connLog:            cfg.ConnectionLog,
		txMempool:          cfg.TxMempool,
		onTxCallback:       cfg.OnTx,
		duplicateSafePeers: make(map[string]struct{}),
		census:             newCensusState(cfg.PrivateCensus, cfg.censusNow),
		backupHomePeers:    make(map[string]struct{}),
		homeOwed:           make(map[string]map[string]time.Time),
		homeHeldUntil:      make(map[string]time.Time),
		homeWorkers:        make(map[string]*homeCatchUpWorker),
		lifecycleCtx:       lifecycleCtx,
		lifecycleCancel:    lifecycleCancel,
		identityRemovalSeq: make(map[string]identityRemoval),
		identityRemovalAge: newIdentityRemovalOrder(),
		maxPeers:           cfgMaxPeers(cfg.MaxPeers),
	}
	m.allowlist = newPeerAllowlist(cfg.Closed, cfg.AllowedPeers, m.classes)
	m.startedAt = time.Now()
	m.catchUpTopics = cfg.CatchUpTopics
	m.catchUpRounds = make(map[string]int)
	m.classCatchUp = make(map[string]struct{})
	m.catchUpCursorKey = newCatchUpCursorKey()
	m.identityKey = cfg.IdentityKey
	if cfg.IdentityKey != nil {
		m.localIdentity = fmt.Sprintf("%x", cfg.IdentityKey.PubKey().Compressed())
	} else if cfg.Wallet != nil {
		identityCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if result, err := cfg.Wallet.GetPublicKey(identityCtx, wallet.GetPublicKeyArgs{IdentityKey: true}, ""); err == nil && result != nil && result.PublicKey != nil {
			m.localIdentity = fmt.Sprintf("%x", result.PublicKey.Compressed())
		}
	}
	m.watch = newPeerWatch(cfg.WatchPeers, m.localIdentity, cfg.PeerSilenceAfter, cfg.WatchClock)
	m.pex = newPeerExchangeState(cfg.PeerExchange, cfg.MaxExchangePeers, cfg.SeedURLs)
	for _, pk := range cfg.LocalPubkeys {
		// Claims arrive in compressed form, so a valid key is stored that way
		// whatever encoding the operator wrote; anything else stays as typed.
		pk = normalizeIdentity(pk)
		if pk == "" {
			continue
		}
		m.localPubkeys[pk] = struct{}{}
	}
	m.startCensusRotation()
	return m
}

// ConnectPeer establishes an authenticated mesh connection to a remote peer.
// Uses go-sdk auth.Peer + WebSocketTransport for BRC-31 identity verification.
// Requires a wallet — returns an error if none was configured.
func (m *Manager) ConnectPeer(ctx context.Context, endpoint string) error {
	_, _, _, err := m.connectPeer(ctx, endpoint, connectPeerOptions{})
	return err
}
