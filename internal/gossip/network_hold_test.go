package gossip

import (
	"context"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"golang.org/x/net/websocket"
)

// recordingPeer is a bare auth.Peer that records the type of every frame it
// receives, so a test can prove what a testnet node did and did not send.
type recordingPeer struct {
	peer  *auth.Peer
	mu    sync.Mutex
	types []MessageType
}

func newRecordingPeer(t *testing.T, transport *ServerWSTransport, opts auth.PeerOptions) *recordingPeer {
	t.Helper()
	rp := &recordingPeer{}
	rp.peer = auth.NewPeer(&opts)
	rp.peer.ListenForGeneralMessages(func(ctx context.Context, senderPK *ec.PublicKey, payload []byte) error {
		if msg, err := Decode(payload); err == nil {
			rp.mu.Lock()
			rp.types = append(rp.types, msg.Type)
			rp.mu.Unlock()
		}
		return nil
	})
	if err := rp.peer.Start(); err != nil {
		t.Fatalf("recording peer start: %v", err)
	}
	// The receive loop dispatches into the remote wallet, whose test logger
	// writes to t. End the loop before the test ends, or that write races the
	// test's completion: close the transport and wait, bounded, for it to return.
	received := make(chan struct{})
	go func() {
		defer close(received)
		transport.StartReceive()
	}()
	t.Cleanup(func() {
		_ = transport.Close()
		select {
		case <-received:
		case <-time.After(5 * time.Second):
			t.Error("the recording peer's receive loop did not stop")
		}
	})
	return rp
}

func (rp *recordingPeer) seen() []MessageType {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	return slices.Clone(rp.types)
}

// leaked reports whether any frame that carries local state (the SHIP set or a
// catch-up request) has arrived.
func (rp *recordingPeer) leaked() bool {
	for _, typ := range rp.seen() {
		if typ == MsgSHIPSync || typ == MsgDataRequest {
			return true
		}
	}
	return false
}

func (rp *recordingPeer) gotBoth() bool {
	seen := rp.seen()
	return slices.Contains(seen, MsgSHIPSync) && slices.Contains(seen, MsgDataRequest)
}

// newHoldManager is a node with a SHIP entry of its own and a catch-up
// topic: the state the connect-time sends carry.
func newHoldManager(t *testing.T, network chainnet.Network) *Manager {
	t.Helper()
	w, identity := newIdentity(t)
	dir := &mockOverlayDir{entries: []struct{ identity, domain, nodeName, version, topic string }{
		{identity, "https://my-node.example", "node", "1.0.0", "anvil:" + string(network)},
	}}
	m := NewManager(ManagerConfig{
		Wallet: w, Network: network, OverlayDir: dir, LocalPubkeys: []string{identity},
		LocalInterests: []string{"topic:"}, CatchUpTopics: []string{"topic:x"}, MaxSeen: 100,
	})
	t.Cleanup(m.Stop)
	return m
}

// TestTestnetSendsNothingBeforeThePeerNetworkIsKnown: a testnet node sends its
// own interest frame, and then neither the SHIP set nor a catch-up request
// until the peer's interest frame has passed the gate with the same network.
// A peer that sends no network, or the other one, is never sent them. Both
// directions; the mainnet node still sends them at once, as it always did.
// This node has no private homes, so the test checks only the SHIP set and
// the catch-up request (leaked); home records go through the same held
// closure and sendApplication's gate (home_claims.go, home_worker.go), which
// this test does not exercise.
func TestTestnetSendsNothingBeforeThePeerNetworkIsKnown(t *testing.T) {
	for _, tc := range []struct {
		name string
		peer string // the network the peer's interest frame names
		same bool
	}{
		{"no network field", "", false},
		{"other network", "mainnet", false},
		{"unknown network", "regtest", false},
		{"same network", "testnet", true},
	} {
		for _, direction := range []string{"outbound", "inbound"} {
			t.Run(direction+"/"+tc.name, func(t *testing.T) {
				frame, err := Encode(MsgTopics, TopicsPayload{Prefixes: []string{""}, Network: tc.peer})
				if err != nil {
					t.Fatal(err)
				}
				m := newHoldManager(t, chainnet.Testnet)
				remoteWallet, _ := newIdentity(t)
				var remote *recordingPeer
				var send func()
				if direction == "outbound" {
					remoteCh := make(chan *recordingPeer, 1)
					ts := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
						transport := NewServerWSTransport(conn)
						remoteCh <- newRecordingPeer(t, transport, auth.PeerOptions{Wallet: remoteWallet, Transport: transport})
						<-transport.Done()
					}))
					defer ts.Close()
					if err := m.ConnectPeer(t.Context(), "ws"+ts.URL[len("http"):]); err != nil {
						t.Fatalf("ConnectPeer: %v", err)
					}
					remote = <-remoteCh
					send = func() { _ = remote.peer.ToPeer(t.Context(), frame, nil, 5000) }
				} else {
					ts := httptest.NewServer(m.MeshHandler())
					defer ts.Close()
					transport, err := NewWSTransportAdapter("ws" + ts.URL[len("http"):])
					if err != nil {
						t.Fatal(err)
					}
					defer transport.Close()
					remote = newRecordingPeer(t, transport, auth.PeerOptions{Wallet: remoteWallet, Transport: transport})
					send = func() {
						if err := remote.peer.ToPeer(t.Context(), frame, nil, 5000); err != nil {
							t.Errorf("peer interest frame: %v", err)
						}
					}
					if tc.same {
						// An inbound peer is only known once it speaks. A frame
						// that is not an interest frame must not release anything.
						ping, _ := Encode(MsgData, struct{}{})
						_ = remote.peer.ToPeer(t.Context(), ping, nil, 5000)
					}
				}
				// Before the peer says which network it is on: its interest
				// frame at most, and no SHIP set or catch-up request.
				time.Sleep(300 * time.Millisecond)
				if remote.leaked() {
					t.Fatalf("frames sent before the peer's network was known: %v", remote.seen())
				}
				send()
				if tc.same {
					waitForMesh(t, 5*time.Second, remote.gotBoth)
					seen := remote.seen()
					if seen[0] != MsgTopics {
						t.Fatalf("the interest frame was not first: %v", seen)
					}
					return
				}
				time.Sleep(300 * time.Millisecond)
				if remote.leaked() {
					t.Fatalf("a peer on another network was sent local state: %v", remote.seen())
				}
			})
		}
	}
}

// TestMainnetStillSendsAtConnect: the mainnet node sends the SHIP set and the
// catch-up request without waiting for the peer's interest frame.
func TestMainnetStillSendsAtConnect(t *testing.T) {
	m := newHoldManager(t, chainnet.Mainnet)
	remoteWallet, _ := newIdentity(t)
	remoteCh := make(chan *recordingPeer, 1)
	ts := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		transport := NewServerWSTransport(conn)
		remoteCh <- newRecordingPeer(t, transport, auth.PeerOptions{Wallet: remoteWallet, Transport: transport})
		<-transport.Done()
	}))
	defer ts.Close()
	if err := m.ConnectPeer(t.Context(), "ws"+ts.URL[len("http"):]); err != nil {
		t.Fatalf("ConnectPeer: %v", err)
	}
	remote := <-remoteCh
	waitForMesh(t, 5*time.Second, remote.gotBoth)
}
