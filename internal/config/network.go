package config

import (
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BurntSushi/toml"
)

// ChainNetwork returns the network [bsv] network names. Parse has already
// refused any other value, so an unparsed value reads as mainnet.
func (c BSVConfig) ChainNetwork() chainnet.Network {
	n, err := chainnet.Parse(c.Network)
	if err != nil {
		return chainnet.Mainnet
	}
	return n
}

// Chain returns the per-network table of the network this config runs on.
func (c *Config) Chain() chainnet.Params { return chainnet.For(c.BSV.ChainNetwork()) }

// PeekNetwork returns the network a config document names, reading only
// [bsv] network: mainnet when the key is absent, the document does not
// decode, or the value is not a network (Parse refuses those).
func PeekNetwork(data []byte) chainnet.Network {
	var doc struct {
		BSV struct {
			Network string `toml:"network"`
		} `toml:"bsv"`
	}
	if _, err := toml.Decode(string(data), &doc); err != nil {
		return chainnet.Mainnet
	}
	n, err := chainnet.Parse(doc.BSV.Network)
	if err != nil {
		return chainnet.Mainnet
	}
	return n
}

// networkDefaultConfig returns the default config for the network data's
// [bsv] network names: defaultConfig with that network's table values and
// release defaults. On mainnet every value is the one defaultConfig already
// holds. A value that is not "mainnet" or "testnet" is refused with a fixed
// message.
func networkDefaultConfig(data []byte) (*Config, error) {
	var doc struct {
		BSV struct {
			Network *string `toml:"network"`
		} `toml:"bsv"`
	}
	n := chainnet.Mainnet
	// A document that does not decode is reported by the full decode.
	if _, err := toml.Decode(string(data), &doc); err == nil && doc.BSV.Network != nil {
		parsed, err := chainnet.Parse(*doc.BSV.Network)
		if err != nil {
			return nil, err
		}
		n = parsed
	}
	cfg := defaultConfig()
	if n == chainnet.Mainnet {
		return cfg, nil
	}
	p, release := chainnet.For(n), ReleaseDefaultsFor(n)
	cfg.BSV.Network = string(n)
	cfg.ARC.network = n
	cfg.ARC.URL, cfg.ARC.SecondaryURL = p.ARCURL, release.SecondaryARCURL
	cfg.Overlay.Topics = []string{p.DefaultTopic}
	cfg.API.ExplorerPublisher = release.ExplorerPublisher
	cfg.Upgrade.DiscoveryAddress = release.DiscoveryAddress
	return cfg, nil
}

// finalizeNetwork applies the network-dependent fallbacks that parse adds
// after decoding (seeds, header-fallback peers, [upgrade]) and refuses a value
// that belongs only to the other network.
func finalizeNetwork(cfg *Config) error {
	n := cfg.BSV.ChainNetwork()
	cfg.ARC.network = n
	if err := finalizeUpgradeFor(&cfg.Upgrade, n); err != nil {
		return err
	}
	return refuseOtherNetworkValues(cfg, n)
}

// The fixed refusals for a value of the other network.
var (
	errOtherNetworkSeed     = errclass.Fixed("bsv.nodes lists a default P2P seed of the other network")
	errOtherNetworkEndpoint = errclass.Fixed("a broadcaster or provider URL is a default endpoint of the other network")
	errOtherNetworkTopic    = errclass.Fixed("overlay.topics lists the other network's default topic")
	errOtherNetworkRelease  = errclass.Fixed("a mesh seed, header-fallback peer or explorer origin is a mainnet release default; testnet has none")
)

// refuseOtherNetworkValues refuses, on testnet only, a config value that is
// one of mainnet's own table values: a default P2P seed, a default
// broadcaster or provider base, the default topic, or a mainnet release
// default. Mainnet refuses nothing here: every config that loaded before the
// network key existed still loads, so a testnet-looking topic or URL on a
// mainnet node is the operator's own business. The release discovery
// address is checked by its version byte (finalizeUpgradeFor).
func refuseOtherNetworkValues(cfg *Config, n chainnet.Network) error {
	if n != chainnet.Testnet {
		return nil
	}
	other := chainnet.For(chainnet.Other(n))
	for _, node := range cfg.BSV.Nodes {
		if slices.Contains(other.P2PSeeds, strings.TrimSpace(node)) {
			return errOtherNetworkSeed
		}
	}
	endpoints := []string{other.ARCURL, other.BSVBroadcasterURL, other.WhatsOnChainURL, other.BitailsURL, other.BananaBlocksURL,
		ReleaseDefaultsFor(other.Network).SecondaryARCURL}
	configured := []string{cfg.ARC.URL, cfg.ARC.SecondaryURL, cfg.Providers.WhatsOnChainURL, cfg.Providers.BitailsURL, cfg.Providers.BananaBlocksURL}
	for _, endpoint := range cfg.ARC.Broadcasters {
		configured = append(configured, endpoint.URL)
	}
	for _, url := range configured {
		url = strings.TrimRight(strings.TrimSpace(url), "/")
		if url != "" && slices.Contains(endpoints, url) {
			return errOtherNetworkEndpoint
		}
	}
	if slices.Contains(cfg.Overlay.Topics, other.DefaultTopic) {
		return errOtherNetworkTopic
	}
	mainnet := ReleaseDefaultsFor(chainnet.Mainnet)
	release := []string{mainnet.MeshSeed, mainnet.HeaderFallbackPeer}
	for _, peer := range append(append([]string(nil), cfg.Mesh.Seeds...), cfg.BSV.HeaderFallbackPeers...) {
		if slices.Contains(release, strings.TrimRight(strings.TrimSpace(peer), "/")) {
			return errOtherNetworkRelease
		}
	}
	if origin, ok := normalizeOutpoint(strings.TrimSpace(cfg.API.ExplorerOrigin)); ok &&
		(origin == mainnet.ExplorerOrigin || slices.Contains(PreviousExplorerOrigins[:], origin)) {
		return errOtherNetworkRelease
	}
	return nil
}

// networkSeeds and networkHeaderFallbackPeers are the network's defaults
// that parse appends: the P2P seeds, and the release header-fallback peer
// (none on testnet).
func networkSeeds(cfg *Config) []string { return cfg.Chain().P2PSeeds }

func networkHeaderFallbackPeers(cfg *Config) []string {
	if peer := ReleaseDefaultsFor(cfg.BSV.ChainNetwork()).HeaderFallbackPeer; peer != "" {
		return []string{peer}
	}
	return nil
}
