package main

import (
	"net/url"
	"strings"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// namedMeshIdentities returns the identities of the mesh peers the operator
// named, as a function the GASP discovery calls each run: the identity keys in
// mesh.allowed_peers, the keys of the peers in mesh.classes, and the identity
// of each peer on a connection this node dialed itself to an endpoint in
// mesh.seeds, peers.seeds or a class peer URL (the endpoint is the operator's,
// and the BRC-31 handshake on that connection proves the identity). An inbound
// connection never names a peer by endpoint, since its endpoint is the
// client's own websocket Origin; it counts only if its identity key is named.
// A dial this node made to a configured seed counts when its identity is
// connected, even if the connection that stayed is the peer's own (a reciprocal
// seed pair keeps the socket the lower identity dialed). The release's default
// seed (config.DefaultMeshSeed) never names a peer, under any spelling of its
// origin (isDefaultMeshSeed). A peer that is only known
// through a heartbeat or gossip is not named. The
// overlay URL such a peer announces is trusted as the operator's own; any
// other peer's is not.
func namedMeshIdentities(cfg *config.Config, manager *gossip.Manager) func() map[string]struct{} {
	return func() map[string]struct{} {
		if manager == nil {
			return namedFromPeers(cfg, nil)
		}
		return namedFromPeers(cfg, manager.DialedPeers())
	}
}

// namedFromPeers is namedMeshIdentities over one snapshot of the connected peers.
func namedFromPeers(cfg *config.Config, connected []gossip.PeerInfo) map[string]struct{} {
	named := make(map[string]struct{})
	add := func(identity string) {
		if canonical := api.CanonicalMeshIdentity(identity); canonical != "" {
			named[canonical] = struct{}{}
		}
	}
	for _, peer := range cfg.Mesh.AllowedPeers {
		add(peer)
	}
	seeds := make(map[string]struct{})
	addSeed := func(endpoint string) {
		// The release's bootstrap seed is written by the guided installer, not
		// chosen by the operator: it never names a peer. Its URLs are public.
		if isDefaultMeshSeed(endpoint) {
			return
		}
		seeds[seedKey(endpoint)] = struct{}{}
	}
	for _, seed := range append(append([]string(nil), cfg.Mesh.Seeds...), cfg.Peers.Seeds...) {
		addSeed(seed)
	}
	for _, class := range cfg.Mesh.Classes {
		for _, peer := range class.Peers {
			if identity, endpoint, err := config.ParseMeshClassPeer(peer); err == nil {
				add(identity)
				if endpoint != "" {
					addSeed(endpoint)
				}
			}
		}
	}
	for _, peer := range connected {
		if !peer.Outbound {
			continue
		}
		if _, isSeed := seeds[seedKey(peer.Endpoint)]; isSeed {
			add(peer.Identity)
		}
	}
	return named
}

func seedKey(endpoint string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(endpoint), "/"))
}

// isDefaultMeshSeed reports whether endpoint is the release's default seed
// under any spelling of the same host, port and path. It goes through the
// origin form the SHIP directory uses (overlay.NormalizeSHIPOrigin: case, a
// trailing dot, default and padded ports, a trailing slash, IDN hosts), after
// folding what is specific to a mesh URL: the query and fragment never reach the
// dial, the path is compared in lower case (as seedKey does), a doubled slash
// in the path is one, and the scheme change ws to wss is folded (ws default port
// 80 and wss 443 each count as the default). The scheme is folded on purpose:
// it is the same host and path, and the exclusion errs toward naming nobody,
// which is the safe side; a different port is still a different seed. A
// different IP or alias of the host is out of scope: it is another URL to this
// comparison.
func isDefaultMeshSeed(endpoint string) bool {
	return meshSeedOrigin(endpoint) == meshSeedOrigin(config.DefaultMeshSeed)
}

func meshSeedOrigin(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" {
		return overlay.NormalizeSHIPOrigin(endpoint)
	}
	switch strings.ToLower(u.Scheme) {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	u.RawQuery, u.Fragment, u.RawPath = "", "", ""
	u.Path = strings.ToLower(u.Path) // seedKey has always compared the whole URL lower-cased
	for strings.Contains(u.Path, "//") {
		u.Path = strings.ReplaceAll(u.Path, "//", "/")
	}
	// The scheme was only the way to apply the default port; both are now the
	// same origin, so it is dropped from the comparison form.
	form := overlay.NormalizeSHIPOrigin(u.String())
	return strings.TrimPrefix(strings.TrimPrefix(form, "https://"), "http://")
}

// announceNamedSHIPHosts tells netguard which of a topic's SHIP hosts were
// announced by a peer the operator named, so the overlay calls to them stay
// Trusted at exactly the announced scheme, host and port. It replaces what the
// topic announced last time, so a peer the operator stopped naming drops out.
func announceNamedSHIPHosts(topic string, hosts []federation.SHIPHost, named map[string]struct{}) {
	var urls []string
	for _, host := range hosts {
		if _, ok := named[api.CanonicalMeshIdentity(host.IdentityKey)]; ok && host.Domain != "" {
			urls = append(urls, host.Domain)
		}
	}
	netguard.SetAnnouncedHosts(announcedSourcePrefix+topic, urls)
}

const announcedSourcePrefix = "gasp:"

// pruneAnnouncedTopics drops what a topic announced once the topic is no longer
// in the sync configuration, so a removed topic's origins stop being Trusted at
// the next run instead of at the next restart.
func pruneAnnouncedTopics(topics map[string]engine.SyncConfiguration) {
	netguard.RetainAnnouncedSources(func(source string) bool {
		topic, ours := strings.CutPrefix(source, announcedSourcePrefix)
		if !ours {
			return true
		}
		_, present := topics[topic]
		return present
	})
}
