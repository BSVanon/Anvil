package gossip

import (
	"log/slog"
	"time"

	"github.com/BSVanon/Anvil/internal/bond"
	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type ManagerConfig struct {
	Wallet         wallet.Interface
	EnvelopeFilter EnvelopeFilter
	Store          *envelope.Store
	Logger         *slog.Logger
	LocalInterests []string
	MaxSeen        int
	OnEnvelope     func(*envelope.Envelope)
	OverlayDir     OverlayDirectory
	BondChecker    *bond.Checker
	// AllowedPeers restricts mesh peering ([mesh] allowed_peers) to these
	// identity public key hexes, inbound and outbound.
	AllowedPeers []string
	Closed       bool
	// CatchUpTopics are topics to request from peers on connect.
	// Ensures new nodes receive critical data (catalog, feeds) immediately.
	CatchUpTopics []string
	// LocalPubkeys are identity pubkey hexes for this node's apps.
	LocalPubkeys  []string
	ConnectionLog *ConnectionLog
	// IdentityKey is the node's private key for signing messages.
	IdentityKey *ec.PrivateKey
	// RatePerSec is the per-peer envelope rate limit (default: 30).
	RatePerSec float64
	// RateBurst is the per-peer burst allowance (default: 100).
	RateBurst int
	// TxMempool enables mesh TX relay. When set, the manager announces
	// txids to peers and responds to tx requests from the local mempool.
	TxMempool Mempool
	// OnTx is called when a new transaction is received via the mesh.
	OnTx OnTxCallback
	// PeerExchange enables heartbeat peer records and exchange dialing.
	PeerExchange bool
	// MaxExchangePeers caps live connections opened by peer exchange.
	MaxExchangePeers int
	// SeedURLs are excluded from exchange dialing and never count toward its cap.
	SeedURLs []string
	// MaxPeers caps authenticated mesh peers, inbound or outbound (default:
	// 64 when <= 0). Configured seeds, allow-listed peers, and peers with a
	// verified bond are exempt and not counted — see mesh_cap.go.
	MaxPeers int
	// Classes are receive-only peer groups. Unlisted suppresses public mesh
	// discovery while retaining explicit member connectivity.
	Classes       []PeerClass
	Unlisted      bool
	PrivateCensus bool
	// Network is the BSV network this node runs on ([bsv] network); empty
	// is mainnet. A peer on the other network is refused (network_gate.go).
	Network   chainnet.Network
	censusNow func() time.Time
	// WatchPeers are identity key hexes ([ops] watch_peers) whose silence
	// WatchedPeerSilence reports; PeerSilenceAfter is the limit. Empty is off.
	WatchPeers       []string
	PeerSilenceAfter time.Duration
	WatchClock       func() time.Time // clock for the silence limit; nil means time.Now
}
