package main

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/gossip"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// An inbound mesh peer's endpoint is the websocket Origin it chose, so a peer
// that sends the configured seed URL as its Origin, with its own BRC-31 key, is
// not named, and the private overlay URL it announced is not Trusted.
func TestInboundPeerClaimingTheSeedURLIsNotNamed(t *testing.T) {
	netguard.ResetOperatorHostsForTest(t)
	netguard.SetOperatorHosts(nil)
	t.Cleanup(func() { netguard.SetAnnouncedHosts("gasp:tm_x", nil) })
	const seed, privateURL = "wss://seed.example/mesh", "https://127.0.0.1:8443"
	attacker := identityHex(t)
	cfg := &config.Config{}
	cfg.Mesh.Seeds = []string{seed}
	named := namedFromPeers(cfg, []gossip.PeerInfo{{Identity: attacker, Endpoint: seed}})
	if _, ok := named[attacker]; ok {
		t.Fatal("an inbound peer that sent the seed URL as its Origin is named")
	}
	announceNamedSHIPHosts("tm_x", []federation.SHIPHost{{IdentityKey: attacker, Domain: privateURL}}, named)
	if netguard.OperatorTrusts(privateURL + "/requestSyncResponse") {
		t.Fatal("the private origin an unnamed inbound peer announced is Trusted")
	}
}

// In gasp_peers = "ship" the remote ls_ship answer is not admission-checked
// here, so a forged advert in it that names a named identity with a private
// domain does not make that origin Trusted. Only an advert in this node's own
// SHIP store does, and only for an identity the operator named.
func TestForgedRemoteShipAnswerNeverMakesAnOriginTrusted(t *testing.T) {
	netguard.ResetOperatorHostsForTest(t)
	netguard.SetOperatorHosts(nil)
	t.Cleanup(func() { netguard.SetAnnouncedHosts("gasp:tm_x", nil) })
	const topic, privateURL, otherURL = "tm_x", "https://127.0.0.1:8443", "https://127.0.0.2:8443"
	namedKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	named := hex.EncodeToString(namedKey.PubKey().Compressed())
	forger := newFederationTestWallet(t)
	eng, _ := newMemberSyncEngine(t, false)
	eng.LookupResolver = &publicationLookupResolver{answer: &lookup.LookupAnswer{
		Type: lookup.AnswerTypeOutputList,
		Outputs: []*lookup.OutputListItem{
			syncTestSHIPAdvertWithIdentity(t, forger, namedKey.PubKey().Compressed(), privateURL, topic),
		},
	}}
	var local []federation.SHIPHost
	ctx := withGASPDiscoveryPolicy(t.Context(), gaspDiscoveryPolicy{
		scope: config.GASPPeersSHIP, self: identityHex(t),
		namedIdentities: func() map[string]struct{} { return map[string]struct{}{named: {}} },
		shipHosts:       func(context.Context, string) ([]federation.SHIPHost, error) { return local, nil },
	})
	if _, err := discoverSHIPSyncPeers(ctx, eng, topic); err != nil {
		t.Fatal(err)
	}
	if netguard.OperatorTrusts(privateURL + "/requestSyncResponse") {
		t.Fatal("a forged remote ls_ship answer made a private origin Trusted")
	}
	local = []federation.SHIPHost{{IdentityKey: named, Domain: privateURL}, {IdentityKey: identityHex(t), Domain: otherURL}}
	if _, err := discoverSHIPSyncPeers(ctx, eng, topic); err != nil {
		t.Fatal(err)
	}
	if !netguard.OperatorTrusts(privateURL + "/requestSyncResponse") {
		t.Error("an advert by a named identity in the local SHIP store is not Trusted")
	}
	if netguard.OperatorTrusts(otherURL + "/requestSyncResponse") {
		t.Error("a locally admitted advert by an unnamed identity is Trusted")
	}
}
