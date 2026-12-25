package gossip

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/chainnet"
)

// TestTestnetApplicationSendNeedsAKnownNetwork: the general send path refuses
// a testnet peer whose interest frame has not passed, so no broadcast or
// re-announce reaches a peer of unknown network.
func TestTestnetApplicationSendNeedsAKnownNetwork(t *testing.T) {
	m := newHoldManager(t, chainnet.Testnet)
	if err := m.sendApplication(strangerHex, sendSHIP, nil, nil, []byte("x")); err != errPeerNetworkUnknown {
		t.Fatalf("send to a peer of unknown network: %v", err)
	}
	if err := m.onTopics(strangerHex, []byte(`{"prefixes":[""],"network":"testnet"}`)); err != nil {
		t.Fatal(err)
	}
	if !m.peerNetworkKnown(strangerHex) {
		t.Fatal("the peer is still unknown after its interest frame")
	}
	if !newHoldManager(t, chainnet.Mainnet).peerNetworkKnown(strangerHex) {
		t.Fatal("a mainnet node holds a send")
	}
}
