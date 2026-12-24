package config

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BurntSushi/toml"
)

// MeshConfig defines Anvil mesh peering via go-sdk auth.Peer + WebSocket.
type MeshConfig struct {
	closureSource settings.Source

	Seeds []string `toml:"seeds"` // WebSocket endpoints of seed peers
	// Classes admit named receive-only peers with per-class topic and rate
	// policy. Unlisted keeps this node out of public mesh discovery views.
	Classes       []MeshClassConfig `toml:"classes"`
	Unlisted      bool              `toml:"unlisted"`
	PrivateCensus bool              `toml:"private_census"`
	// PeerExchange advertises and dials authenticated heartbeat peer records.
	PeerExchange     bool   `toml:"peer_exchange"`
	AdvertiseURL     string `toml:"advertise_url"`
	MaxExchangePeers int    `toml:"max_exchange_peers"`

	// Closed enables closed mode even with an empty allowed_peers.
	// Effective closed mode is closed OR a non-empty allowed_peers.
	Closed bool `toml:"closed"`
	// AllowedPeers lists member identity public keys (hex) for mesh peering.
	AllowedPeers []string `toml:"allowed_peers"`

	MinBondSats  int      `toml:"min_bond_sats"`  // minimum bond UTXO required to peer (0 = no bond required)
	BondCheckURL string   `toml:"bond_check_url"` // UTXO lookup API (default: WoC)
	LocalPubkeys []string `toml:"local_pubkeys"`  // app pubkeys exempt from double-publish slashing on this node
	RatePerSec   float64  `toml:"rate_per_sec"`   // per-peer envelope rate limit (default: 30)
	RateBurst    int      `toml:"rate_burst"`     // per-peer burst allowance (default: 100)

	// MaxPeers caps authenticated mesh peers, inbound or outbound (default
	// 64; must be positive — 0 or negative is a config error, not
	// "unlimited"). Configured seeds, allow-listed peers (closed-network
	// mode), and peers with a verified bond are exempt and not counted.
	// Sized for small operator boxes that need to stay up as the mesh
	// scales past 50 nodes: see docs/MESH_PEERING.md.
	MaxPeers int `toml:"max_peers"`
	// ConnectionLogMaxBytes caps <data_dir>/mesh/connections.jsonl. Past the
	// cap the file is renamed to connections.jsonl.1 (replacing any older
	// one) and a new file starts, so the log holds at most about twice the
	// cap. 0 writes no file; negative is a config error. Default 8 MiB.
	ConnectionLogMaxBytes int64  `toml:"connection_log_max_bytes"`
	BondCacheTTL          string `toml:"bond_cache_ttl"`
	BondRequestTimeout    string `toml:"bond_request_timeout"`
}

// EffectiveMeshClosed is the closure rule for configured or normalized members.
func EffectiveMeshClosed(closed bool, memberCount int) bool {
	return closed || memberCount > 0
}

func (c MeshConfig) EffectiveClosed() bool {
	return EffectiveMeshClosed(c.Closed, len(c.AllowedPeers))
}

// ClosureSource reports the layer that supplied the loaded closure setting.
func (c MeshConfig) ClosureSource() settings.Source {
	if c.closureSource == "" {
		return settings.SourceDefault
	}
	return c.closureSource
}

func (c MeshConfig) closureKeyLeaf() string {
	if c.Closed {
		return "closed"
	}
	return "allowed_peers"
}

func (c *MeshConfig) recordOverlayClosureSource(overlay []byte) {
	c.recordClosureSource(settings.SourceOverlay, slices.Contains(settings.DocumentKeys(overlay, Config{}), "mesh."+c.closureKeyLeaf()))
}

// definedIgnoringCase reports whether the decoded file sets path, matching
// each segment as the decoder does: ignoring case. A quoted key that holds a
// dot is one segment, so it never stands for the nested key.
func definedIgnoringCase(md toml.MetaData, path ...string) bool {
	for _, key := range md.Keys() {
		if len(key) == len(path) && slices.EqualFunc(key, path, strings.EqualFold) {
			return true
		}
	}
	return false
}

func (c *MeshConfig) recordClosureSource(source settings.Source, defined bool) {
	if defined {
		c.closureSource = source
	}
}

func (c MeshConfig) BondCacheTTLDuration() time.Duration { return durationValue(c.BondCacheTTL) }
func (c MeshConfig) BondRequestTimeoutDuration() time.Duration {
	return durationValue(c.BondRequestTimeout)
}

// DeprecatedMeshConfig retains the complete legacy mesh-alias field shape so
// legacy values and type errors decode identically. Finalization uses Seeds
// only; policy remains exclusive to [mesh].
type DeprecatedMeshConfig struct {
	Seeds            []string `toml:"seeds"`
	PeerExchange     bool     `toml:"peer_exchange"`
	AdvertiseURL     string   `toml:"advertise_url"`
	MaxExchangePeers int      `toml:"max_exchange_peers"`
	AllowedPeers     []string `toml:"allowed_peers"`
	MinBondSats      int      `toml:"min_bond_sats"`
	BondCheckURL     string   `toml:"bond_check_url"`
	LocalPubkeys     []string `toml:"local_pubkeys"`
	RatePerSec       float64  `toml:"rate_per_sec"`
	RateBurst        int      `toml:"rate_burst"`
	MaxPeers         int      `toml:"max_peers"`
}

// DefaultMeshConnectionLogMaxBytes is the default for mesh.connection_log_max_bytes.
const DefaultMeshConnectionLogMaxBytes int64 = 8 << 20

func defaultMeshConfig() MeshConfig {
	return MeshConfig{PrivateCensus: true, PeerExchange: true, MaxExchangePeers: 8, MaxPeers: 64, ConnectionLogMaxBytes: DefaultMeshConnectionLogMaxBytes, BondCacheTTL: "1h", BondRequestTimeout: "10s"}
}

func finalizeMeshConfig(mesh *MeshConfig, deprecated DeprecatedMeshConfig) error {
	mesh.Seeds = configuredMeshSeeds(mesh.Seeds, deprecated.Seeds)
	if mesh.MaxExchangePeers < 0 || mesh.MaxExchangePeers > 64 {
		return fmt.Errorf("mesh.max_exchange_peers must be between 0 and 64")
	}
	if mesh.MaxPeers <= 0 {
		return fmt.Errorf("mesh.max_peers must be a positive number, got %d", mesh.MaxPeers)
	}
	if mesh.ConnectionLogMaxBytes < 0 {
		return fmt.Errorf("mesh.connection_log_max_bytes must be zero or a positive number, got %d", mesh.ConnectionLogMaxBytes)
	}
	if mesh.AdvertiseURL != "" {
		if err := validateMeshAdvertiseURL(mesh.AdvertiseURL); err != nil {
			return fmt.Errorf("mesh.advertise_url: %w", err)
		}
	}
	if err := finalizeMeshClasses(mesh); err != nil {
		return err
	}
	return nil
}

func configuredMeshSeeds(seeds, legacySeeds []string) []string {
	if len(seeds) == 0 && len(legacySeeds) > 0 {
		return legacySeeds
	}
	return seeds
}

func validateMeshAdvertiseURL(raw string) error {
	if len(raw) > 512 {
		return fmt.Errorf("must be at most 512 bytes")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return fmt.Errorf("scheme must be ws:// or wss://")
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("host is required")
	}
	if u.User != nil {
		return fmt.Errorf("userinfo is not allowed")
	}
	if u.RawQuery != "" {
		return fmt.Errorf("query is not allowed")
	}
	if u.Fragment != "" {
		return fmt.Errorf("fragment is not allowed")
	}
	return nil
}
