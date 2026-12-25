package gossip

import (
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/auth"
	"golang.org/x/net/websocket"
)

// dialSilentPeer connects m to a remote that completes the handshake and then
// sends nothing of its own, and returns that remote with a function that makes
// it send its interest frame (network "testnet").
func dialSilentPeer(t *testing.T, m *Manager) (*recordingPeer, func()) {
	t.Helper()
	remoteWallet, _ := newIdentity(t)
	remoteCh := make(chan *recordingPeer, 1)
	ts := httptest.NewServer(websocket.Handler(func(conn *websocket.Conn) {
		transport := NewServerWSTransport(conn)
		remoteCh <- newRecordingPeer(t, transport, auth.PeerOptions{Wallet: remoteWallet, Transport: transport})
		<-transport.Done()
	}))
	t.Cleanup(ts.Close)
	if err := m.ConnectPeer(t.Context(), "ws"+ts.URL[len("http"):]); err != nil {
		t.Fatalf("ConnectPeer: %v", err)
	}
	remote := <-remoteCh
	frame, err := Encode(MsgTopics, TopicsPayload{Prefixes: []string{""}, Network: "testnet"})
	if err != nil {
		t.Fatal(err)
	}
	return remote, func() { _ = remote.peer.ToPeer(t.Context(), frame, nil, 5000) }
}

// onlyPeer returns the manager's one mesh peer.
func onlyPeer(t *testing.T, m *Manager) *MeshPeer {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, mp := range m.peers {
		return mp
	}
	t.Fatal("no mesh peer")
	return nil
}

// TestTestnetClosesAPeerThatNeverProvesItsNetwork: a testnet node closes an
// admitted peer that has not sent the interest frame within the bound, with
// the fixed reason network_proof_timeout, and drops the held sends. A peer
// that sends it in time is kept and gets them. The bound is short here
// (networkProofWait); the real one is networkProofTimeout.
func TestTestnetClosesAPeerThatNeverProvesItsNetwork(t *testing.T) {
	const bound = 700 * time.Millisecond
	if networkProofTimeout != 60*time.Second {
		t.Fatalf("networkProofTimeout %v, want 60s", networkProofTimeout)
	}
	t.Run("silent peer is closed", func(t *testing.T) {
		m := newHoldManager(t, chainnet.Testnet)
		m.networkProofWait = bound
		remote, _ := dialSilentPeer(t, m)
		mp := onlyPeer(t, m)
		m.mu.RLock()
		held := mp.heldConnectSends != nil && mp.proofTimer != nil
		m.mu.RUnlock()
		if !held {
			t.Fatal("the connect-time sends were not held with a deadline")
		}
		waitForMesh(t, 10*time.Second, func() bool { return m.PeerCount() == 0 })
		m.mu.RLock()
		reason, heldAfter, timerAfter := mp.closeReason, mp.heldConnectSends != nil, mp.proofTimer != nil
		m.mu.RUnlock()
		if reason != networkProofReason || heldAfter || timerAfter {
			t.Fatalf("close reason %q, held closure kept %v, timer kept %v", reason, heldAfter, timerAfter)
		}
		if remote.leaked() {
			t.Fatalf("local state was sent to a peer that never proved its network: %v", remote.seen())
		}
	})
	t.Run("peer in time stays", func(t *testing.T) {
		m := newHoldManager(t, chainnet.Testnet)
		m.networkProofWait = bound
		remote, send := dialSilentPeer(t, m)
		send()
		waitForMesh(t, 5*time.Second, remote.gotBoth)
		time.Sleep(bound + 500*time.Millisecond)
		if m.PeerCount() != 1 {
			t.Fatalf("a peer that proved its network in time was closed (peers %d)", m.PeerCount())
		}
		m.mu.RLock()
		timer := onlyPeerLocked(m).proofTimer
		m.mu.RUnlock()
		if timer != nil {
			t.Fatal("the deadline was left running after the peer proved its network")
		}
	})
}

func onlyPeerLocked(m *Manager) *MeshPeer {
	for _, mp := range m.peers {
		return mp
	}
	return &MeshPeer{}
}

// TestMainnetHasNoNetworkProofDeadline: a mainnet node starts no deadline.
func TestMainnetHasNoNetworkProofDeadline(t *testing.T) {
	m := newHoldManager(t, chainnet.Mainnet)
	m.networkProofWait = 100 * time.Millisecond
	remote, _ := dialSilentPeer(t, m)
	waitForMesh(t, 5*time.Second, remote.gotBoth)
	time.Sleep(500 * time.Millisecond)
	if m.PeerCount() != 1 {
		t.Fatalf("a mainnet peer was closed by a network deadline (peers %d)", m.PeerCount())
	}
	m.mu.RLock()
	timer := onlyPeerLocked(m).proofTimer
	m.mu.RUnlock()
	if timer != nil {
		t.Fatal("a mainnet node started a network-proof timer")
	}
}

// TestTestnetCatchUpWaitsForTheNetworkWithoutTheHold: with the connect-time
// hold switched off (skipConnectHold), a testnet node still sends no
// MsgDataRequest, and no SHIP set, to a peer whose network is unknown. The
// control: the same setup on mainnet does send both, so the check can see a
// leak.
func TestTestnetCatchUpWaitsForTheNetworkWithoutTheHold(t *testing.T) {
	m := newHoldManager(t, chainnet.Testnet)
	m.skipConnectHold = true
	remote, send := dialSilentPeer(t, m)
	waitForMesh(t, 5*time.Second, func() bool { return slices.Contains(remote.seen(), MsgTopics) })
	time.Sleep(400 * time.Millisecond)
	if remote.leaked() {
		t.Fatalf("a peer of unknown network was sent local state: %v", remote.seen())
	}
	// Once it has shown its network, the request goes out as ever.
	send()
	mp := onlyPeer(t, m)
	// bindPeerIdentity rewrites IdentityPK under m.mu on every inbound frame,
	// so the identity is read once under that lock and passed on.
	m.mu.RLock()
	identity, authPeer := peerIdentity(mp), mp.Peer
	m.mu.RUnlock()
	waitForMesh(t, 5*time.Second, func() bool { return m.peerNetworkKnown(identity) })
	m.requestCatchUp(authPeer, identity)
	waitForMesh(t, 5*time.Second, func() bool { return slices.Contains(remote.seen(), MsgDataRequest) })

	control := newHoldManager(t, chainnet.Mainnet)
	control.skipConnectHold = true
	controlRemote, _ := dialSilentPeer(t, control)
	waitForMesh(t, 5*time.Second, controlRemote.gotBoth)
}

// TestNetworkProofExpiryClaimsTheHeldSends: the peer's interest frame lands
// after the deadline's check and before its close (forced by
// afterProofCheck). The release that frame triggers finds the held sends
// already claimed by the expiry and runs nothing, and the peer is closed with
// the deadline's reason.
func TestNetworkProofExpiryClaimsTheHeldSends(t *testing.T) {
	m := newHoldManager(t, chainnet.Testnet)
	m.networkProofWait = time.Hour // the test runs the expiry itself
	_, send := dialSilentPeer(t, m)
	mp := onlyPeer(t, m)
	var ran atomic.Int32
	m.mu.Lock()
	identity, held := peerIdentity(mp), mp.heldConnectSends != nil
	mp.heldConnectSends = func() { ran.Add(1) }
	m.mu.Unlock()
	if !held {
		t.Fatal("the connect-time sends were not held")
	}
	m.afterProofCheck = func() {
		send()
		waitForMesh(t, 5*time.Second, func() bool { return m.peerNetworkKnown(identity) })
		m.releaseConnectSends(identity)
	}
	m.expireNetworkProof(mp, identity)
	if n := ran.Load(); n != 0 {
		t.Fatalf("the held sends ran %d time(s) for a peer the deadline closed", n)
	}
	m.mu.RLock()
	reason, closed := mp.closeReason, mp.closed
	m.mu.RUnlock()
	if !closed || reason != networkProofReason {
		t.Fatalf("peer closed %v with reason %q, want %q", closed, reason, networkProofReason)
	}
}
