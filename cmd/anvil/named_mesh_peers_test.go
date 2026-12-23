package main

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func identityHex(t *testing.T) string {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(key.PubKey().Compressed())
}

// The operator's named mesh peers are the allowed identities, the class peers,
// and the identity behind a connection this node dialed to a seed endpoint. A
// connected peer that reached the node some other way is not named.
func TestNamedFromPeersListsOnlyWhatTheOperatorNamed(t *testing.T) {
	allowed, class, seeded, stranger := identityHex(t), identityHex(t), identityHex(t), identityHex(t)
	cfg := &config.Config{}
	cfg.Mesh.AllowedPeers = []string{allowed}
	cfg.Mesh.Classes = []config.MeshClassConfig{{Name: "c", Peers: []string{class}}}
	cfg.Mesh.Seeds = []string{"wss://seed.example/ws"}
	got := namedFromPeers(cfg, []gossip.PeerInfo{
		{Identity: seeded, Endpoint: "wss://Seed.example/ws/", Outbound: true},
		{Identity: stranger, Endpoint: "wss://other.example/ws", Outbound: true},
	})
	for identity, want := range map[string]bool{allowed: true, class: true, seeded: true, stranger: false} {
		if _, ok := got[identity]; ok != want {
			t.Errorf("identity %s named = %v, want %v", identity[:8], ok, want)
		}
	}
	if len(namedFromPeers(&config.Config{}, nil)) != 0 {
		t.Error("a config that names no peer names an identity")
	}
}

// A LAN mesh pair with the default gasp_peers="mesh": the named seed's
// announced overlay URL stays Trusted at exactly the announced origin, an
// unnamed mesh peer's private URL is refused, and a named peer's URL on another
// port than it announced is not trusted. A peer the operator stops naming drops
// out at the next discovery.
func TestNamedMeshPeerAnnouncedURLStaysTrusted(t *testing.T) {
	netguard.ResetOperatorHostsForTest(t)
	netguard.SetOperatorHosts(nil)
	t.Cleanup(func() { netguard.SetAnnouncedHosts("gasp:tm_x", nil) })
	named, unnamed := identityHex(t), identityHex(t)
	const namedURL, unnamedURL = "https://192.168.1.20:8443", "https://192.168.1.21:8443"
	hosts := []federation.SHIPHost{{IdentityKey: named, Domain: namedURL}, {IdentityKey: unnamed, Domain: unnamedURL}}
	namedSet := map[string]struct{}{named: {}}
	policy := gaspDiscoveryPolicy{
		scope: config.GASPPeersMesh,
		meshIdentities: func() map[string]struct{} {
			return map[string]struct{}{named: {}, unnamed: {}}
		},
		namedIdentities: func() map[string]struct{} { return namedSet },
		shipHosts: func(context.Context, string) ([]federation.SHIPHost, error) {
			return hosts, nil
		},
	}
	peers, err := discoverMeshSHIPSyncPeers(context.Background(), "https://self.example", "tm_x", policy)
	if err != nil || len(peers) != 2 {
		t.Fatalf("peers %v, err %v: discovery itself must be unchanged", peers, err)
	}
	for url, want := range map[string]bool{
		namedURL + "/requestSyncResponse":                  true,
		unnamedURL + "/requestSyncResponse":                false,
		"https://192.168.1.20:9443/requestSyncResponse":    false,
		"http://192.168.1.20:8443/requestSyncResponse":     false,
		"https://192.168.1.20:8443/requestForeignGASPNode": true,
	} {
		if got := netguard.OperatorTrusts(url); got != want {
			t.Errorf("OperatorTrusts(%s) = %v, want %v", url, got, want)
		}
	}
	namedSet = map[string]struct{}{}
	if _, err := discoverMeshSHIPSyncPeers(context.Background(), "https://self.example", "tm_x", policy); err != nil {
		t.Fatal(err)
	}
	if netguard.OperatorTrusts(namedURL) {
		t.Error("a peer the operator no longer names is still trusted")
	}
}

// The daemon hands the operator's overlay hosts to netguard: applying a config
// makes exactly its peers and trackers Trusted, and header_wire.go does it
// right after the network is configured and before the first outbound call.
func TestDaemonWiringSetsTheOperatorHosts(t *testing.T) {
	netguard.ResetOperatorHostsForTest(t)
	cfg, err := config.Parse([]byte("[overlay]\nship_trackers = [\"http://10.0.0.7:9333\"]\nnamed_peers = [\"https://peer.example\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	applyOperatorOverlayHosts(cfg)
	for url, want := range map[string]bool{
		"http://10.0.0.7:9333/lookup":    true,
		"https://peer.example/lookup":    true,
		"http://10.0.0.7:9444/lookup":    false,
		"https://learned.example/lookup": false,
	} {
		if got := netguard.OperatorTrusts(url); got != want {
			t.Errorf("OperatorTrusts(%s) = %v, want %v", url, got, want)
		}
	}
	requireTopLevelCalls(t, "header_wire.go", "wireHeader",
		"mustConfigureNetwork", "applyOperatorOverlayHosts", "checkForUpdate")
}

// The GASP discovery policy is built with the operator's named peers: without
// namedIdentities, LAN mesh pairs fall back to Public and are refused.
func TestDaemonWiringGivesGASPDiscoveryTheNamedPeers(t *testing.T) {
	requireLiveStartedLiteral(t, "api_wire.go", "wireAPI", "rt", "startGASP", "gaspDiscoveryPolicy",
		"namedIdentities", "namedMeshIdentities", "cfg", "gossipMgr")
}
