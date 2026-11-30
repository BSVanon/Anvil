package api

import (
	"fmt"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/gossip"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestPublicSSEFiltersOnlyPresenceForUnlistedIdentity(t *testing.T) {
	key, _ := ec.NewPrivateKey()
	identity := fmt.Sprintf("%x", key.PubKey().Compressed())
	server := testServer(t)
	server.gossipMgr = gossip.NewManager(gossip.ManagerConfig{
		Unlisted: true, AllowedPeers: []string{identity},
	})
	data := &envelope.Envelope{Topic: "relayed:data", Pubkey: identity}
	if !server.envelopeVisibleToSubscriber(data, false) {
		t.Fatal("public SSE hid relayed data signed by an unlisted identity")
	}
	heartbeat := &envelope.Envelope{Topic: "mesh:heartbeat", Pubkey: identity}
	if server.envelopeVisibleToSubscriber(heartbeat, false) {
		t.Fatal("public SSE admitted an unlisted member heartbeat")
	}
	if !server.envelopeVisibleToSubscriber(heartbeat, true) {
		t.Fatal("operator SSE lost its raw envelope view")
	}
}
