package gossip

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/envelope"
)

// relayFixture is a manager with n directly connected peers. Each peer is
// open (no peer class) unless the test adds it to the closed-mesh list.
type relayFixture struct {
	manager  *Manager
	localKey *ec.PrivateKey
	ids      []string
	local    []*auth.Peer
	remote   []*auth.Peer
}

func newRelayFixture(t *testing.T, n int) *relayFixture {
	t.Helper()
	localKey, _ := ec.NewPrivateKey()
	localID := fmt.Sprintf("%x", localKey.PubKey().Compressed())
	store, err := envelope.NewStore(t.TempDir(), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := NewManager(ManagerConfig{
		Wallet: sdkwallet.NewTestWallet(t, localKey), Store: store, IdentityKey: localKey,
		LocalPubkeys: []string{localID}, LocalInterests: []string{""},
	})
	f := &relayFixture{manager: manager, localKey: localKey}
	for i := 0; i < n; i++ {
		peerKey, _ := ec.NewPrivateKey()
		id := fmt.Sprintf("%x", peerKey.PubKey().Compressed())
		left, right := newMemoryHomeTransportPair()
		localPeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, localKey), Transport: left})
		remotePeer := auth.NewPeer(&auth.PeerOptions{Wallet: sdkwallet.NewTestWallet(t, peerKey), Transport: right})
		remotePeer.ListenForGeneralMessages(func(context.Context, *ec.PublicKey, []byte) error { return nil })
		if err := localPeer.Start(); err != nil {
			t.Fatal(err)
		}
		if err := remotePeer.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = localPeer.Stop(); _ = remotePeer.Stop() })
		manager.peers[id] = &MeshPeer{Peer: localPeer, IdentityPK: peerKey.PubKey(), admitted: true}
		manager.interests[id] = []string{""}
		// Establish the session so a later send can succeed.
		if err := manager.sendControl(localPeer, peerKey.PubKey(), interestControl{Prefixes: []string{""}}); err != nil {
			t.Fatalf("session: %v", err)
		}
		f.ids = append(f.ids, id)
		f.local = append(f.local, localPeer)
		f.remote = append(f.remote, remotePeer)
	}
	return f
}

func (f *relayFixture) broadcast(t *testing.T, topic string) {
	t.Helper()
	env := &envelope.Envelope{Type: "data", Topic: topic, Payload: `{}`, TTL: 300, Timestamp: time.Now().Unix()}
	env.Sign(f.localKey)
	f.manager.BroadcastEnvelope(env)
}

func relayedNow() (public, private uint64) {
	view := counters.Default.Operator().Families
	return view[counters.EnvelopesRelayed].Total, view[counters.EnvelopesRelayedPrivate].Total
}

// An envelope is counted once however many peers got it, and only when it
// reached at least one.
func TestRelayCountsOncePerEnvelopeThatReachedAPeer(t *testing.T) {
	f := newRelayFixture(t, 3)
	pub, priv := relayedNow()
	f.broadcast(t, "topic:one")
	if p, q := relayedNow(); p != pub+1 || q != priv {
		t.Fatalf("3 peers: public %d->%d private %d->%d, want exactly +1 public", pub, p, priv, q)
	}
	f.broadcast(t, "topic:two")
	if p, _ := relayedNow(); p != pub+2 {
		t.Fatalf("second envelope: public = %d, want %d", p, pub+2)
	}
}

func TestRelayCountsNothingOnFailure(t *testing.T) {
	f := newRelayFixture(t, 1)
	_ = f.local[0].Stop()
	_ = f.remote[0].Stop()
	f.manager.peers[f.ids[0]].Peer = auth.NewPeer(&auth.PeerOptions{
		Wallet: sdkwallet.NewTestWallet(t, f.localKey), Transport: &failingHomeTransport{}}) // the write fails
	pub, priv := relayedNow()
	f.broadcast(t, "topic:failing")
	if p, q := relayedNow(); p != pub || q != priv {
		t.Fatalf("a failed send counted: public %d->%d private %d->%d", pub, p, priv, q)
	}
}

func TestRelayHeartbeatsAreNotTraffic(t *testing.T) {
	pub, priv := relayedNow()
	countRelayedEnvelope(sendEnvelope, "mesh:heartbeat", true, true)
	countRelayedEnvelope(sendHeartbeat, "topic:x", true, true)
	countRelayedEnvelope(sendCatchUpResponse, "topic:x", true, true)
	if p, q := relayedNow(); p != pub || q != priv {
		t.Fatalf("non-envelope or presence traffic counted: %d->%d %d->%d", pub, p, priv, q)
	}
}

// Traffic that went to a closed-mesh member or a private-class peer counts
// only into the operator-only twin, never into the public family.
func TestRelayToProtectedPeersCountsOnlyIntoThePrivateTwin(t *testing.T) {
	f := newRelayFixture(t, 1)
	f.manager.allowlist.set = map[string]struct{}{f.ids[0]: {}} // a closed-mesh member
	pub, priv := relayedNow()
	f.broadcast(t, "topic:members")
	if p, q := relayedNow(); p != pub || q != priv+1 {
		t.Fatalf("member relay: public %d->%d private %d->%d, want public flat and private +1", pub, p, priv, q)
	}
	if got := counters.Default.Operator().Families[counters.EnvelopesRelayedPrivate]; got.Public {
		t.Fatal("the private twin is registered as a public family")
	}
	if _, ok := counters.Default.Public().Totals[counters.EnvelopesRelayedPrivate]; ok {
		t.Fatal("the private twin reached the public view")
	}
}

func TestRelayToPrivateClassCountsOnlyIntoThePrivateTwin(t *testing.T) {
	f := newClassSendFixture(t, PeerClass{
		Name: "vault", ReceiveTopics: []string{"topic:"}, SendTopics: []string{"topic:"},
		Exposure: "private", RatePerSec: 5, RateBurst: 50,
	})
	pub, priv := relayedNow()
	f.manager.BroadcastEnvelope(f.signedEnvelope(t, "topic:item"))
	if p, q := relayedNow(); p != pub || q != priv+1 {
		t.Fatalf("private class relay: public %d->%d private %d->%d, want public flat and private +1", pub, p, priv, q)
	}
}

func TestRelayToPublicClassCountsIntoThePublicFamily(t *testing.T) {
	f := newClassSendFixture(t, PeerClass{
		Name: "feed", ReceiveTopics: []string{"topic:"}, SendTopics: []string{"topic:"},
		Exposure: "public", RatePerSec: 5, RateBurst: 50,
	})
	pub, priv := relayedNow()
	f.manager.BroadcastEnvelope(f.signedEnvelope(t, "topic:item"))
	if p, q := relayedNow(); p != pub+1 || q != priv {
		t.Fatalf("public class relay: public %d->%d private %d->%d, want public +1 and private flat", pub, p, priv, q)
	}
}
