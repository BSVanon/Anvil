package gossip

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-sdk/auth"
	"golang.org/x/net/websocket"
)

func TestClosedMeshInboundAdmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		closed  bool
		members []string
		class   bool
		admit   bool
	}{
		{name: "explicit closed refuses unknown", closed: true},
		{name: "explicit closed admits class", closed: true, class: true, admit: true},
		{name: "empty list stays open", admit: true},
		{name: "member list still closes mesh", members: []string{strangerHex}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listenerWallet, _ := newIdentity(t)
			dialerWallet, identity := newIdentity(t)
			cfg := ManagerConfig{Wallet: listenerWallet, Closed: tc.closed, AllowedPeers: tc.members}
			if tc.class {
				cfg.Classes = []PeerClass{{Name: "feed", Peers: []string{identity}, ReceiveTopics: []string{"feed:"}}}
			}
			manager := NewManager(cfg)
			defer manager.Stop()
			server := httptest.NewServer(manager.MeshHandler())
			defer server.Close()

			transport, err := NewWSTransportAdapter("ws" + server.URL[len("http"):])
			if err != nil {
				t.Fatal(err)
			}
			defer transport.Close()
			dialer := newRawCountingPeerOn(t, transport, auth.PeerOptions{Wallet: dialerWallet, Transport: transport})
			announcement, err := Encode(MsgTopics, TopicsPayload{Capabilities: []string{exactRemovalCapability}})
			if err != nil {
				t.Fatal(err)
			}
			if err := dialer.peer.ToPeer(t.Context(), announcement, nil, 5000); err != nil {
				t.Fatalf("dialer ToPeer: %v", err)
			}

			if tc.admit {
				waitForMesh(t, 5*time.Second, func() bool { return manager.hasIdentityConnection(identity) })
				manager.mu.RLock()
				_, capable := manager.duplicateSafePeers[identity]
				manager.mu.RUnlock()
				if !capable {
					t.Fatal("admitted peer's exact-removal capability was not recorded")
				}
				wantOrigin := envelope.OpenOrigin()
				if tc.closed {
					wantOrigin = envelope.MemberOrigin()
				}
				if got := manager.originForPeer(identity); got != wantOrigin {
					t.Fatalf("ingress origin = %+v, want %+v", got, wantOrigin)
				}
				if manager.allowlist.isMember(identity) {
					t.Fatal("identity with no allowed_peers entry counted as a member")
				}
				return
			}

			select {
			case <-transport.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("listener did not disconnect the unknown peer")
			}
			if got := dialer.received.Load(); got != 0 {
				t.Fatalf("refused peer received %d application messages", got)
			}
			if manager.hasIdentityConnection(identity) {
				t.Fatal("listener admitted the unknown peer")
			}
			manager.mu.RLock()
			_, capable := manager.duplicateSafePeers[identity]
			manager.mu.RUnlock()
			if capable {
				t.Fatal("refused peer left an exact-removal capability entry")
			}
		})
	}
}

func TestClosedMeshRejectsUnknownSeed(t *testing.T) {
	localWallet, _ := newIdentity(t)
	seedWallet, _ := newIdentity(t)
	received := make(chan *rawCountingPeer, 1)
	server := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		transport := NewServerWSTransport(conn)
		received <- newRawCountingPeerOn(t, transport, auth.PeerOptions{Wallet: seedWallet, Transport: transport})
		<-transport.Done()
	}))
	defer server.Close()

	manager := NewManager(ManagerConfig{Wallet: localWallet, Closed: true})
	defer manager.Stop()
	_, _, _, err := manager.connectPeer(t.Context(), "ws"+server.URL[len("http"):], connectPeerOptions{seed: true, dialTimeout: 5 * time.Second})
	if !errors.Is(err, errPeerRefused) {
		t.Fatalf("seed dial error = %v, want peer refusal", err)
	}
	seed := <-received
	if got := seed.received.Load(); got != 0 {
		t.Fatalf("refused seed received %d application messages", got)
	}
	if got := manager.PeerCount(); got != 0 {
		t.Fatalf("closed mesh has %d peers after refusing seed", got)
	}
}

func TestClosedMeshPublicationWithoutManager(t *testing.T) {
	policy := NewPublicationPolicy(PublicationPolicyConfig{Closed: true})
	if policy.PublicPeerView().PublishTopology {
		t.Fatal("explicitly closed mesh publishes topology without a live manager")
	}
}
