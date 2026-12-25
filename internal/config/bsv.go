package config

import (
	"net/url"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
)

const defaultHeaderStaleAfterSecs = 1800

type BSVConfig struct {
	// Network is the BSV network this node runs on: "mainnet" (the default
	// and the value when the key is absent) or "testnet". It selects every
	// per-network value in internal/chainnet and is refused at load
	// otherwise. Set it at install; the data dir records it at first start.
	Network            string   `toml:"network"`
	Nodes              []string `toml:"nodes"`
	DefaultSeeds       bool     `toml:"default_seeds"`
	DialTimeout        string   `toml:"dial_timeout"`
	ReadTimeout        string   `toml:"read_timeout"`
	LargeTxReadTimeout string   `toml:"large_tx_read_timeout"`
	WriteTimeout       string   `toml:"write_timeout"`
	HeaderPeerTimeout  string   `toml:"header_peer_timeout"`
	// HeaderSyncIntervalSecs is how often the node polls its BSV peers for new
	// block headers. Lower = tighter tip tracking (headers agree with canonical
	// sooner and orphans reorg out faster) at the cost of more frequent P2P
	// handshakes. 0 or unset → default 30s (down from the historic 120s).
	HeaderSyncIntervalSecs int `toml:"header_sync_interval_secs"`
	// HeaderStaleAfterSecs is the maximum age of the stored tip header before a
	// trusted HTTPS fallback is consulted even when a BSV P2P peer is connected.
	// 0 or unset → default 1800s.
	HeaderStaleAfterSecs int `toml:"header_stale_after_secs"`

	// HeaderFallbackPeers are HTTPS base URLs of TRUSTED Anvil nodes (e.g.
	// "https://node.example.com") this node pulls headers from when its BSV P2P
	// peers are all unreachable or the stored tip is stale — the mesh header
	// self-heal. A canonical default (defaultHeaderFallbackPeers) is baked into
	// the binary and appended here on load, so the self-heal is active after
	// `anvil upgrade` with NO config edit —
	// the same posture as the default BSV P2P seeds. Operators may prepend their
	// own trusted peers (tried first) or turn the fallback off entirely with
	// HeaderFallbackDisabled. TRUST MODEL — headers fetched from these peers are
	// applied through the same validation as BSV P2P headers (per-header PoW: hash
	// ≤ stated target, prev-hash linkage, cumulative most-work, and the header
	// rules: the proof-of-work limit, the checkpoint block and the difficulty
	// floor) but the exact difficulty adjustment (DAA) is only observed, so a
	// source could in principle feed a chain easier than the DAA allows, though
	// not below the floor. This is the standard SPV-header
	// trust model — you trust the (few, baked-in or operator-listed) peers, which
	// is why the source is a fixed default, NOT auto-discovered from the gossip
	// mesh: a SHIP/SLAP-advertised peer is not trust-qualified for header authority.
	HeaderFallbackPeers []string `toml:"header_fallback_peers"`

	// HeaderFallbackDisabled turns the mesh header self-heal off entirely (no
	// default peer, no operator peers). Left false, the baked-in default applies.
	// An operator only needs this to opt a node out of consulting any HTTPS header
	// fallback (e.g. a node that must never reach outside its own BSV P2P peers).
	HeaderFallbackDisabled bool `toml:"header_fallback_disabled"`

	// HeaderRulesEnforce chooses what the header store does with a header that
	// breaks a header rule: the proof-of-work limit, the checkpoint block or the
	// difficulty floor. True, the default and the value when the key is absent,
	// rejects it. False keeps it, as v3.6.2 kept it, and counts it under
	// headers.rules in /status, which then warns; the node logs a warning at
	// startup and anvil doctor reports the setting. It is a way out for a node
	// whose sync stops on a rule while the cause is found, not a setting to
	// leave on.
	HeaderRulesEnforce bool `toml:"header_rules_enforce"`
}

func (c BSVConfig) DialTimeoutDuration() time.Duration { return durationValue(c.DialTimeout) }
func (c BSVConfig) ReadTimeoutDuration() time.Duration { return durationValue(c.ReadTimeout) }
func (c BSVConfig) LargeTxReadTimeoutDuration() time.Duration {
	return durationValue(c.LargeTxReadTimeout)
}
func (c BSVConfig) WriteTimeoutDuration() time.Duration { return durationValue(c.WriteTimeout) }
func (c BSVConfig) HeaderPeerTimeoutDuration() time.Duration {
	return durationValue(c.HeaderPeerTimeout)
}

// defaultBSVSeeds is the canonical set of BSV P2P peers the header syncer pulls
// block headers from. The syncer (cmd/anvil/main.go) tries each in order and
// rotates to the next on any failure, so it needs more than one to survive a
// single flaky peer dropping the version handshake. These are appended as
// fallbacks to whatever the operator configured — which also repairs older
// single-peer configs written by earlier `anvil deploy` templates, at runtime,
// with no config edit needed on upgrade.
var defaultBSVSeeds = chainnet.For(chainnet.Mainnet).P2PSeeds

// isTrustedHeaderPeerURL reports whether a header_fallback_peers entry is safe to
// trust as a header source. Headers from it are not checked against the exact
// difficulty adjustment (it is only observed), so the transport MUST be
// authenticated (https) — a plaintext peer would let a network MITM substitute
// the header stream, turning transport into header authority. An explicit
// loopback http URL is allowed for local/dev use only.
func isTrustedHeaderPeerURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	// A header peer is an API base URL (an optional path prefix is allowed, e.g.
	// https://host/anvil); a query or fragment is never valid and is rejected.
	if u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		switch u.Hostname() {
		case "localhost", "127.0.0.1", "::1":
			return true
		}
	}
	return false
}

// FilterTrustedHeaderPeers splits header_fallback_peers into entries safe to use
// (https, or loopback http for dev) and rejected ones, so the caller can warn
// about insecure/malformed peers loudly without ever trusting them.
func FilterTrustedHeaderPeers(peers []string) (valid, rejected []string) {
	for _, p := range peers {
		if isTrustedHeaderPeerURL(p) {
			valid = append(valid, strings.TrimSpace(p))
		} else {
			rejected = append(rejected, p)
		}
	}
	return valid, rejected
}

// ensureFallbackSeeds returns the operator-configured peers with any missing
// canonical seeds appended (deduped, order-preserving). Configured peers are
// tried first; the defaults act purely as fallbacks, so a node whose config
// lists a single (possibly flaky) peer always has others to rotate to.
func ensureFallbackSeeds(nodes []string) []string {
	return ensureFallbackSeedsFrom(nodes, defaultBSVSeeds)
}

// ensureFallbackSeedsFrom is ensureFallbackSeeds with a network's seeds.
func ensureFallbackSeedsFrom(nodes, defaults []string) []string {
	seen := make(map[string]bool, len(nodes)+len(defaults))
	out := make([]string, 0, len(nodes)+len(defaults))
	for _, n := range nodes {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	for _, s := range defaults {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// defaultHeaderFallbackPeers is the canonical set of TRUSTED Anvil nodes a node
// pulls block headers from over HTTPS when its BSV P2P header sync is down — the
// mesh header self-heal. Like defaultBSVSeeds, these ship in the binary so the
// self-heal is active after `anvil upgrade` with no per-node config edit. Same
// trust posture as the default P2P seeds: baked into the installed binary,
// operator-overridable, and NOT auto-discovered from untrusted gossip. The
// fallback is consulted only when every P2P peer failed a sync round (see
// cmd/anvil/main.go), so a healthy node never calls these.
var defaultHeaderFallbackPeers = []string{
	DefaultHeaderFallbackPeer,
}

// ensureHeaderFallbackPeers returns the operator-configured header peers with the
// canonical defaults appended (deduped, order-preserving) — operator peers are
// tried first. Any entry whose host matches selfPublicURL is dropped so a node
// never header-syncs from itself (notably the default node, which is its own
// public URL). If disabled is true the fallback is off entirely (returns nil),
// honoring an explicit operator opt-out.
//
// If suppressDefault is true ([overlay] named_peers is set — closed network),
// the baked-in default peer is never appended, so a closed-network node never
// contacts it; the operator's own peers list still applies as-is, so a node
// that wants the HTTPS header catch-up in closed-network mode lists its own
// trusted peers explicitly instead of relying on the public default.
func ensureHeaderFallbackPeers(peers []string, selfPublicURL string, disabled, suppressDefault bool) []string {
	return ensureHeaderFallbackPeersFrom(peers, selfPublicURL, disabled, suppressDefault, defaultHeaderFallbackPeers)
}

// ensureHeaderFallbackPeersFrom is ensureHeaderFallbackPeers with a
// network's default peers (none on testnet).
func ensureHeaderFallbackPeersFrom(peers []string, selfPublicURL string, disabled, suppressDefault bool, defaults []string) []string {
	if disabled {
		return nil
	}
	selfHost := ""
	if u, err := url.Parse(strings.TrimSpace(selfPublicURL)); err == nil {
		selfHost = strings.ToLower(u.Hostname())
	}
	seen := make(map[string]bool, len(peers)+len(defaults))
	out := make([]string, 0, len(peers)+len(defaults))
	add := func(list []string) {
		for _, p := range list {
			p = strings.TrimSpace(p)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			if selfHost != "" {
				if u, err := url.Parse(p); err == nil && strings.ToLower(u.Hostname()) == selfHost {
					continue // never header-sync from ourselves
				}
			}
			out = append(out, p)
		}
	}
	add(peers)
	if !suppressDefault {
		add(defaults)
	}
	return out
}
