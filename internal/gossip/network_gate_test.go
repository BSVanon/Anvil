package gossip

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/auth"
)

// TestMeshRefusesPeerOnOtherNetwork: a node admits a peer whose interest
// frame names its own network (none is mainnet) and closes a peer whose
// frame names the other network or an unknown one.
func TestMeshRefusesPeerOnOtherNetwork(t *testing.T) {
	for _, tc := range []struct {
		name  string
		local chainnet.Network
		peer  string
		admit bool
	}{
		{name: "mainnet admits a peer that sends none", local: chainnet.Mainnet, admit: true},
		{name: "mainnet refuses testnet", local: chainnet.Mainnet, peer: "testnet"},
		{name: "testnet refuses a peer that sends none", local: chainnet.Testnet},
		{name: "testnet refuses mainnet", local: chainnet.Testnet, peer: "mainnet"},
		{name: "testnet refuses an unknown network", local: chainnet.Testnet, peer: "regtest"},
		{name: "testnet admits testnet", local: chainnet.Testnet, peer: "testnet", admit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listenerWallet, _ := newIdentity(t)
			dialerWallet, identity := newIdentity(t)
			manager := NewManager(ManagerConfig{Wallet: listenerWallet, Network: tc.local})
			defer manager.Stop()
			server := httptest.NewServer(manager.MeshHandler())
			defer server.Close()
			transport, err := NewWSTransportAdapter("ws" + server.URL[len("http"):])
			if err != nil {
				t.Fatal(err)
			}
			defer transport.Close()
			dialer := newRawCountingPeerOn(t, transport, auth.PeerOptions{Wallet: dialerWallet, Transport: transport})
			announcement, err := Encode(MsgTopics, TopicsPayload{Prefixes: []string{""}, Network: tc.peer})
			if err != nil {
				t.Fatal(err)
			}
			if err := dialer.peer.ToPeer(t.Context(), announcement, nil, 5000); err != nil {
				t.Fatalf("dialer ToPeer: %v", err)
			}
			if tc.admit {
				waitForMesh(t, 5*time.Second, func() bool {
					manager.mu.RLock()
					defer manager.mu.RUnlock()
					_, ok := manager.interests[identity]
					return ok && manager.hasIdentityConnection(identity)
				})
				// End both sides inside the subtest: the test wallets log to
				// this subtest's t, so no goroutine may outlive it.
				_ = transport.Close()
				<-transport.Done()
				waitForMesh(t, 5*time.Second, func() bool { return !manager.hasIdentityConnection(identity) })
				return
			}
			select {
			case <-transport.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the node did not close the peer on the other network")
			}
			waitForMesh(t, 5*time.Second, func() bool { return !manager.hasIdentityConnection(identity) })
			manager.mu.RLock()
			_, recorded := manager.interests[identity]
			manager.mu.RUnlock()
			if recorded {
				t.Fatal("the refused peer's interests were recorded")
			}
		})
	}
}

// TestTestnetDropsFramesBeforeTheInterestFrame: a testnet node processes no
// other frame from a peer until that peer's interest frame has passed the
// gate; a mainnet node gates only the interest frame.
func TestTestnetDropsFramesBeforeTheInterestFrame(t *testing.T) {
	wallet, _ := newIdentity(t)
	test := NewManager(ManagerConfig{Wallet: wallet, Network: chainnet.Testnet})
	defer test.Stop()
	main := NewManager(ManagerConfig{Wallet: wallet})
	defer main.Stop()
	for _, typ := range []MessageType{MsgData, MsgSHIPSync, MsgDataRequest, MsgForward, MsgHomeCopy} {
		if drop, err := test.gatePeerNetwork(strangerHex, &Message{Type: typ}); !drop || err != nil {
			t.Fatalf("testnet %s before the interest frame: drop=%v err=%v", typ, drop, err)
		}
		if drop, err := main.gatePeerNetwork(strangerHex, &Message{Type: typ}); drop || err != nil {
			t.Fatalf("mainnet %s: drop=%v err=%v", typ, drop, err)
		}
	}
	frame := &Message{Type: MsgTopics, Data: []byte(`{"prefixes":[""],"network":"testnet"}`)}
	if drop, err := test.gatePeerNetwork(strangerHex, frame); drop || err != nil {
		t.Fatalf("testnet interest frame: drop=%v err=%v", drop, err)
	}
	if err := test.onTopics(strangerHex, frame.Data); err != nil {
		t.Fatal(err)
	}
	if drop, err := test.gatePeerNetwork(strangerHex, &Message{Type: MsgData}); drop || err != nil {
		t.Fatalf("testnet data after the interest frame: drop=%v err=%v", drop, err)
	}
	if _, err := main.gatePeerNetwork(strangerHex, frame); !errors.Is(err, errPeerNetworkMismatch) {
		t.Fatalf("mainnet took a testnet interest frame: %v", err)
	}
}

// TestInterestFrameCarriesTheNetwork: a testnet node names testnet in its
// interest frame; a mainnet node's frame has no network field, the bytes it
// sent before this field existed.
func TestInterestFrameCarriesTheNetwork(t *testing.T) {
	wallet, _ := newIdentity(t)
	main := NewManager(ManagerConfig{Wallet: wallet})
	defer main.Stop()
	test := NewManager(ManagerConfig{Wallet: wallet, Network: chainnet.Testnet})
	defer test.Stop()
	mainFrame, err := interestControl(main.interestAnnouncement(strangerHex)).encodeControl()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(mainFrame, []byte("network")) {
		t.Fatalf("mainnet interest frame carries a network field: %s", mainFrame)
	}
	if got := test.interestAnnouncement(strangerHex).Network; got != "testnet" {
		t.Fatalf("testnet interest frame network %q", got)
	}
}
