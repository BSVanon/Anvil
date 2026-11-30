package gossip

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func ExportUnlistedTestAddPeer(m *Manager, identity string, key *ec.PublicKey, endpoint string) {
	m.mu.Lock()
	m.peers[normalizeIdentity(identity)] = &MeshPeer{
		IdentityPK: key, Endpoint: endpoint, ConnectedAt: time.Now(), admitted: true,
	}
	m.interests[normalizeIdentity(identity)] = []string{"surface:"}
	m.mu.Unlock()
}

func ExportUnlistedTestSetPeer(m *Manager, identity string, unlisted bool) {
	m.setPeerUnlisted(identity, unlisted)
}

func ExportUnlistedTestAddSlash(m *Manager, warning SlashWarningPayload) {
	m.slashTracker.addWarning(warning)
}

func ExportUnlistedTestObserveAdvert(m *Manager, env *envelope.Envelope) {
	m.observePeerAdvert(env)
}

func ExportUnlistedTestAddRecordingPeer(t *testing.T, m *Manager, peerKey *ec.PrivateKey) <-chan []byte {
	t.Helper()
	localKey, _ := ec.NewPrivateKey()
	left, right := newMemoryHomeTransportPair()
	localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
	remotePeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, peerKey), Transport: right})
	received := make(chan []byte, 2)
	remotePeer.ListenForGeneralMessages(func(_ context.Context, _ *ec.PublicKey, payload []byte) error {
		received <- append([]byte(nil), payload...)
		return nil
	})
	if err := localPeer.Start(); err != nil {
		t.Fatal(err)
	}
	if err := remotePeer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = localPeer.Stop(); _ = remotePeer.Stop() })
	identity := fmt.Sprintf("%x", peerKey.PubKey().Compressed())
	m.mu.Lock()
	m.peers[identity] = &MeshPeer{Peer: localPeer, IdentityPK: peerKey.PubKey(), admitted: true}
	m.interests[identity] = []string{""}
	m.mu.Unlock()
	return received
}
