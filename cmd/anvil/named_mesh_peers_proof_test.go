package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// A peer is named by proof this node holds: its identity key is listed, or it
// is on a connection this node dialed to a configured endpoint. A connection
// the peer opened never names it by endpoint.
func TestNamedFromPeersCountsOnlyDialedEndpointsAndKeys(t *testing.T) {
	const seed, peerSeed, classURL = "wss://seed.example/mesh", "wss://peers.example/mesh", "wss://class.example/mesh"
	seedID, classID, listedID := identityHex(t), identityHex(t), identityHex(t)
	cfg := &config.Config{}
	cfg.Mesh.Seeds = []string{seed}
	cfg.Peers.Seeds = []string{peerSeed}
	cfg.Mesh.Classes = []config.MeshClassConfig{{Name: "c", Peers: []string{classID + "@" + classURL}}}
	for _, tc := range []struct {
		name string
		peer gossip.PeerInfo
		want bool
	}{
		{"dialed mesh seed", gossip.PeerInfo{Identity: seedID, Endpoint: seed, Outbound: true}, true},
		{"dialed peers seed", gossip.PeerInfo{Identity: seedID, Endpoint: peerSeed, Outbound: true}, true},
		{"dialed class URL", gossip.PeerInfo{Identity: seedID, Endpoint: classURL, Outbound: true}, true},
		{"dialed other URL", gossip.PeerInfo{Identity: seedID, Endpoint: "wss://other.example/mesh", Outbound: true}, false},
		{"inbound, Origin is the seed", gossip.PeerInfo{Identity: seedID, Endpoint: seed}, false},
		{"inbound, Origin is the class URL", gossip.PeerInfo{Identity: seedID, Endpoint: classURL}, false},
	} {
		got := namedFromPeers(cfg, []gossip.PeerInfo{tc.peer})
		if _, ok := got[seedID]; ok != tc.want {
			t.Errorf("%s: named = %v, want %v", tc.name, ok, tc.want)
		}
	}
	// The class peer's key names it whichever way it connects.
	got := namedFromPeers(cfg, []gossip.PeerInfo{{Identity: classID, Endpoint: "wss://anything.example"}})
	if _, ok := got[classID]; !ok {
		t.Error("a class peer key is not named")
	}
	// An inbound connection from the seed's real identity counts only if that
	// identity is named by key.
	inbound := []gossip.PeerInfo{{Identity: listedID, Endpoint: seed}}
	if _, ok := namedFromPeers(cfg, inbound)[listedID]; ok {
		t.Error("an inbound connection named an unlisted identity")
	}
	cfg.Mesh.AllowedPeers = []string{listedID}
	if _, ok := namedFromPeers(cfg, inbound)[listedID]; !ok {
		t.Error("an allowed_peers key is not named on an inbound connection")
	}
}

// A peer the operator stops naming loses its origin at the next discovery even
// when another named peer still announces: the set is replaced, not merged.
func TestAnnouncedOriginsAreReplacedPerDiscovery(t *testing.T) {
	netguard.ResetOperatorHostsForTest(t)
	netguard.SetOperatorHosts(nil)
	t.Cleanup(func() { netguard.SetAnnouncedHosts("gasp:tm_x", nil) })
	first, second := identityHex(t), identityHex(t)
	const firstURL, secondURL = "https://192.168.1.20:8443", "https://192.168.1.21:8443"
	hosts := []federation.SHIPHost{{IdentityKey: first, Domain: firstURL}, {IdentityKey: second, Domain: secondURL}}
	announceNamedSHIPHosts("tm_x", hosts, map[string]struct{}{first: {}, second: {}})
	if !netguard.OperatorTrusts(firstURL) || !netguard.OperatorTrusts(secondURL) {
		t.Fatal("both named peers' origins should be Trusted")
	}
	announceNamedSHIPHosts("tm_x", hosts, map[string]struct{}{second: {}})
	if netguard.OperatorTrusts(firstURL) {
		t.Error("a peer un-named between two discoveries kept its origin")
	}
	if !netguard.OperatorTrusts(secondURL) {
		t.Error("the peer still named lost its origin")
	}
}

// What a topic announced is dropped once the topic is gone from the sync
// configuration, at the start of the next run.
func TestRemovedTopicDropsItsAnnouncedOrigins(t *testing.T) {
	netguard.ResetOperatorHostsForTest(t)
	netguard.SetOperatorHosts(nil)
	t.Cleanup(func() {
		netguard.SetAnnouncedHosts("gasp:tm_kept", nil)
		netguard.SetAnnouncedHosts("gasp:tm_gone", nil)
	})
	id := identityHex(t)
	named := map[string]struct{}{id: {}}
	const keptURL, goneURL = "https://192.168.1.20:8443", "https://192.168.1.21:8443"
	announceNamedSHIPHosts("tm_kept", []federation.SHIPHost{{IdentityKey: id, Domain: keptURL}}, named)
	announceNamedSHIPHosts("tm_gone", []federation.SHIPHost{{IdentityKey: id, Domain: goneURL}}, named)
	pruneAnnouncedTopics(map[string]engine.SyncConfiguration{"tm_kept": {}})
	if !netguard.OperatorTrusts(keptURL) {
		t.Error("a topic still configured lost its origins")
	}
	if netguard.OperatorTrusts(goneURL) {
		t.Error("a topic no longer configured kept its origins")
	}
	// The sync run does the pruning itself, with no topic left to sync.
	eng, _ := newMemberSyncEngine(t, false)
	eng.SyncConfiguration = map[string]engine.SyncConfiguration{}
	if err := syncStandardPeersOnce(t.Context(), eng, nil, nil, nil, nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	if netguard.OperatorTrusts(keptURL) {
		t.Error("a sync run over a configuration without the topic left its origins Trusted")
	}
}
