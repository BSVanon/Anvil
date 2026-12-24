package main

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// The release's bootstrap seed is written by the installer, not chosen by the
// operator: the identity that answers it is never named, whichever list holds
// it and under each spelling of the same origin and path listed below. Any other
// seed in the same lists still names. A different IP or alias of the default
// host is out of scope: it is another URL to this comparison, and an operator
// who writes it chose it.
func TestReleaseDefaultSeedNeverNamesAPeer(t *testing.T) {
	const other = "wss://lan.example/mesh"
	id := identityHex(t)
	for name, mutate := range map[string]func(*config.Config, string){
		"mesh.seeds":  func(c *config.Config, u string) { c.Mesh.Seeds = []string{u} },
		"peers.seeds": func(c *config.Config, u string) { c.Peers.Seeds = []string{u} },
	} {
		for _, spelling := range defaultSeedSpellings() {
			cfg := &config.Config{}
			mutate(cfg, spelling)
			// The dial used the spelling the operator wrote, so that is the
			// endpoint the manager reports for it.
			got := namedFromPeers(cfg, []gossip.PeerInfo{{Identity: id, Endpoint: spelling, Outbound: true}})
			if _, named := got[id]; named {
				t.Errorf("%s %q named the default seed's identity", name, spelling)
			}
		}
		cfg := &config.Config{}
		mutate(cfg, other)
		got := namedFromPeers(cfg, []gossip.PeerInfo{{Identity: id, Endpoint: other, Outbound: true}})
		if _, named := got[id]; !named {
			t.Errorf("%s %q did not name its own seed", name, other)
		}
	}
	// The guided install writes the default seed beside an operator's own.
	cfg := &config.Config{}
	cfg.Mesh.Seeds = []string{config.DefaultMeshSeed, other}
	lan, release := identityHex(t), identityHex(t)
	got := namedFromPeers(cfg, []gossip.PeerInfo{
		{Identity: release, Endpoint: config.DefaultMeshSeed, Outbound: true},
		{Identity: lan, Endpoint: other, Outbound: true},
	})
	if _, named := got[release]; named {
		t.Error("the default seed named a peer beside an operator seed")
	}
	if _, named := got[lan]; !named {
		t.Error("the operator's seed was not named beside the default seed")
	}
	// A key the operator wrote by hand is still named by key.
	cfg.Mesh.AllowedPeers = []string{release}
	if _, named := namedFromPeers(cfg, nil)[release]; !named {
		t.Error("an allowed_peers key was not named")
	}
}

// Two nodes that list each other in mesh.seeds keep one connection, the one the
// lower identity dialed. Each node still names the other, so the GASP pull to a
// peer's private overlay URL works in both directions.
func TestReciprocalSeedPairNamesEachOther(t *testing.T) {
	keyA, _ := ec.NewPrivateKey()
	keyB, _ := ec.NewPrivateKey()
	newNode := func(key *ec.PrivateKey) *gossip.Manager {
		return gossip.NewManager(gossip.ManagerConfig{Wallet: wallet.NewTestWallet(t, key), IdentityKey: key, MaxSeen: 100})
	}
	mgrA, mgrB := newNode(keyA), newNode(keyB)
	defer mgrA.Stop()
	defer mgrB.Stop()
	serverA, serverB := httptest.NewServer(mgrA.MeshHandler()), httptest.NewServer(mgrB.MeshHandler())
	defer serverA.Close()
	defer serverB.Close()
	urlA, urlB := "ws"+serverA.URL[len("http"):], "ws"+serverB.URL[len("http"):]
	cfgA, cfgB := &config.Config{}, &config.Config{}
	cfgA.Mesh.Seeds, cfgB.Mesh.Seeds = []string{urlB}, []string{urlA}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go mgrA.ConnectSeedWithReconnect(ctx, urlB, 40*time.Millisecond)
	go mgrB.ConnectSeedWithReconnect(ctx, urlA, 40*time.Millisecond)
	idA, idB := hex.EncodeToString(keyA.PubKey().Compressed()), hex.EncodeToString(keyB.PubKey().Compressed())
	namesOther := func() bool {
		_, a := namedMeshIdentities(cfgA, mgrA)()[idB]
		_, b := namedMeshIdentities(cfgB, mgrB)()[idA]
		return a && b
	}
	for deadline := time.Now().Add(10 * time.Second); !namesOther() && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	if _, ok := namedMeshIdentities(cfgA, mgrA)()[idB]; !ok {
		t.Errorf("node A (%s) does not name its seed B", idA[:8])
	}
	if _, ok := namedMeshIdentities(cfgB, mgrB)()[idA]; !ok {
		t.Errorf("node B (%s) does not name its seed A", idB[:8])
	}
	// A node that lists no seeds names nobody, whoever is connected.
	if got := namedMeshIdentities(&config.Config{}, mgrA)(); len(got) != 0 {
		t.Errorf("a node with no named peers names %v", got)
	}
}

// defaultSeedSpellings are respellings of config.DefaultMeshSeed that dial the
// same URL: case, a trailing slash, the other scheme (ws and wss are one origin
// here, on purpose: the same host and path, and the exclusion errs toward
// naming nobody), the default port, padding on it, a trailing dot, a query and
// a doubled slash.
func defaultSeedSpellings() []string {
	host := strings.TrimSuffix(strings.TrimPrefix(config.DefaultMeshSeed, "wss://"), "/mesh")
	return []string{
		config.DefaultMeshSeed,
		strings.ToUpper(config.DefaultMeshSeed),
		config.DefaultMeshSeed + "/",
		"ws://" + host + "/mesh",
		"wss://" + host + ":443/mesh",
		"wss://" + host + ":0443/mesh",
		"ws://" + host + ":80/mesh",
		"wss://" + host + "./mesh",
		"wss://" + host + "/mesh?x=1",
		"wss://" + host + "//mesh",
		"  wss://" + host + "/mesh  ",
	}
}

// A seed that differs from the default in host, port or path is another seed:
// it still names.
func TestDefaultSeedExclusionFoldsOnlySpellings(t *testing.T) {
	host := strings.TrimSuffix(strings.TrimPrefix(config.DefaultMeshSeed, "wss://"), "/mesh")
	id := identityHex(t)
	for _, other := range []string{
		"wss://" + host + "/other",
		"wss://" + host + ":8443/mesh",
		"ws://" + host + ":443/mesh", // not ws's default port
		"wss://" + host + ":80/mesh", // not wss's default port
		"wss://other." + host + "/mesh",
		"wss://lan.example/mesh",
	} {
		cfg := &config.Config{}
		cfg.Mesh.Seeds = []string{other}
		got := namedFromPeers(cfg, []gossip.PeerInfo{{Identity: id, Endpoint: other, Outbound: true}})
		if _, named := got[id]; !named {
			t.Errorf("%q was excluded as the default seed", other)
		}
	}
}
