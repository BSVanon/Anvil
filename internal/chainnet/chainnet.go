// Package chainnet is the one table of per-network values: which BSV
// network a node runs on ([bsv] network, "mainnet" by default, or
// "testnet") and every value that differs between the two. Every other
// package reads those values from here; a source-scan test
// (scan_test.go) fails when a mainnet constant is written anywhere else.
//
// Release defaults (the mesh seed, header-fallback peer, explorer origin and
// publisher, release discovery address, secondary ARC URL) are not here:
// they stay in internal/config/release_defaults.go, the one file that names
// them, and are empty on testnet.
package chainnet

import (
	"strings"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/libsv/go-p2p/wire"
)

// Network names one BSV network. The zero value is not a network; Parse
// maps an empty string to Mainnet.
type Network string

const (
	Mainnet Network = "mainnet"
	Testnet Network = "testnet"
)

// ErrUnknownNetwork is the fixed refusal for a [bsv] network value that is
// neither "mainnet" nor "testnet".
var ErrUnknownNetwork = errclass.Fixed("bsv.network must be \"mainnet\" or \"testnet\"")

// Parse returns the network a [bsv] network value names. An empty value is
// Mainnet, so a config without the key keeps running on mainnet.
func Parse(value string) (Network, error) {
	switch strings.TrimSpace(value) {
	case "", string(Mainnet):
		return Mainnet, nil
	case string(Testnet):
		return Testnet, nil
	}
	return "", ErrUnknownNetwork
}

// Genesis is a network's genesis block header, field by field.
type Genesis struct {
	Version    int32
	MerkleRoot string // display (big-endian) hex
	Time       int64  // Unix seconds
	Bits       uint32
	Nonce      uint32
	Hash       string // display hex of the header's hash
}

// Checkpoint is a block the header store requires at its height.
type Checkpoint struct {
	Height uint32
	Hash   string // display hex
}

// Params is everything that differs between the networks. For returns a
// fresh copy, so a caller may change its slices.
type Params struct {
	Network Network

	// P2P.
	WireNet  wire.BitcoinNet // the P2P message magic
	P2PSeeds []string        // default [bsv] nodes, host:port

	// Header rules (internal/headers).
	Genesis    Genesis
	PowLimit   string // consensus.powLimit, big-endian hex
	Checkpoint Checkpoint
	// Checkpoints are further blocks the header store requires at their
	// heights, in ascending order; empty on mainnet, whose one checkpoint is
	// Checkpoint. Unlike Checkpoint they do not move the difficulty floor:
	// the floor starts at RuleFrom or Checkpoint, whichever is higher.
	Checkpoints []Checkpoint
	// RuleFrom is the height above which the difficulty floor and the
	// observe-only difficulty check apply.
	RuleFrom  uint32
	DAAHeight uint32 // consensus.daaHeight
	// MinDifficultyBlocks is consensus.fPowAllowMinDifficultyBlocks: a block
	// whose time is more than twice the target spacing after its parent's
	// may claim the proof-of-work limit.
	MinDifficultyBlocks bool

	// Script verification.
	ScriptHeights scriptflag.ActivationHeights

	// Addresses, wallet, overlay, chaintracks, payment and manifest labels.
	AddressVersion     byte            // P2PKH version byte
	WalletNetwork      string          // go-wallet-toolbox defs.BSVNetwork value
	OverlayNetwork     overlay.Network // go-sdk overlay network preset
	ChaintracksNetwork string          // chaintracks "network" value
	PaymentNetwork     string          // x402 discovery and manifest "network" label
	DefaultTopic       string          // default [overlay] topics entry

	// Default provider and broadcaster bases. Empty means the network has no
	// endpoint confirmed in that provider's own documentation: the provider
	// is off by default and doctor says so.
	ARCURL            string
	BSVBroadcasterURL string
	WhatsOnChainURL   string
	BitailsURL        string
	BananaBlocksURL   string

	// SLAPTrackers is the default SHIP/SLAP tracker set (go-sdk's).
	SLAPTrackers []string
}

// For returns the table for n. An unknown n gets mainnet's table, as an
// empty [bsv] network does; config refuses unknown values before this.
func For(n Network) Params {
	if n == Testnet {
		return testnetParams()
	}
	return mainnetParams()
}

// MainnetAddresses is the network flag go-sdk's address constructors
// (script.NewAddressFromPublicKey, NewAddressFromPublicKeyHash and their
// siblings) take: true builds the mainnet version byte, false the testnet one.
// Every constructor call passes it from the table, most through
// Active().MainnetAddresses(); the source scan (scan_test.go) refuses a
// literal true or false there.
func (p Params) MainnetAddresses() bool { return p.AddressVersion == mainnetAddressVersion }

var mainnetAddressVersion = mainnetParams().AddressVersion

// Networks lists every network, mainnet first.
func Networks() []Network { return []Network{Mainnet, Testnet} }

// Other returns the network that is not n.
func Other(n Network) Network {
	if n == Testnet {
		return Mainnet
	}
	return Testnet
}

var active atomic.Pointer[Params]

// SetActive sets the network this process runs on. The daemon calls it once,
// right after loading its config and before any store opens or any outbound
// call; packages whose defaults are not passed in from config read Active.
func SetActive(n Network) {
	p := For(n)
	active.Store(&p)
}

// Active returns the table for the network this process runs on: mainnet
// until SetActive is called. Callers must not change the returned slices.
func Active() *Params {
	if p := active.Load(); p != nil {
		return p
	}
	p := For(Mainnet)
	active.CompareAndSwap(nil, &p)
	return active.Load()
}

// IsTestnet reports whether this process runs on testnet.
func IsTestnet() bool { return Active().Network == Testnet }
