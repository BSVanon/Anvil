package gossip

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func dialedEndpointFor(m *Manager, identity string) (string, bool) {
	for _, p := range m.DialedPeers() {
		if p.Identity == identity && p.Outbound {
			return p.Endpoint, true
		}
	}
	return "", false
}

// In a reciprocal seed pair the higher identity keeps the socket the lower
// identity dialed, so its own dial ends as a duplicate. Its own dial still
// proved the peer, so both nodes list the other as dialed at the seed URL.
func TestReciprocalSeedPairBothSidesCountTheSeedAsDialed(t *testing.T) {
	keyA, _ := ec.NewPrivateKey()
	keyB, _ := ec.NewPrivateKey()
	mgrA := managerWithKey(t, keyA, ManagerConfig{})
	mgrB := managerWithKey(t, keyB, ManagerConfig{})
	defer mgrA.Stop()
	defer mgrB.Stop()
	serverA := httptest.NewServer(mgrA.MeshHandler())
	serverB := httptest.NewServer(mgrB.MeshHandler())
	defer serverA.Close()
	defer serverB.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgrA.ConnectSeedWithReconnect(ctx, websocketURL(serverB.URL), 40*time.Millisecond)
	go mgrB.ConnectSeedWithReconnect(ctx, websocketURL(serverA.URL), 40*time.Millisecond)
	identityA := fmt.Sprintf("%x", keyA.PubKey().Compressed())
	identityB := fmt.Sprintf("%x", keyB.PubKey().Compressed())
	urlOf := map[*Manager]string{mgrA: websocketURL(serverA.URL), mgrB: websocketURL(serverB.URL)}
	higher, lower, higherID, lowerID := mgrA, mgrB, identityA, identityB
	if identityA < identityB {
		higher, lower, higherID, lowerID = mgrB, mgrA, identityB, identityA
	}
	// Wait for the pair to converge on one socket each; before that both dials
	// can be connected as outbound at once.
	waitForMesh(t, 8*time.Second, func() bool {
		_, ok1 := dialedEndpointFor(higher, lowerID)
		_, ok2 := dialedEndpointFor(lower, higherID)
		return ok1 && ok2 && higher.PeerCount() == 1 && lower.PeerCount() == 1 &&
			directionForIdentity(higher, lowerID) == "inbound"
	})
	if got, _ := dialedEndpointFor(higher, lowerID); got != urlOf[lower] {
		t.Errorf("higher identity lists its seed at %q, want %q", got, urlOf[lower])
	}
	if got, _ := dialedEndpointFor(lower, higherID); got != urlOf[higher] {
		t.Errorf("lower identity lists its seed at %q, want %q", got, urlOf[higher])
	}
	if directionForIdentity(higher, lowerID) != "inbound" {
		t.Fatalf("the higher identity kept %q, the case under test is the inbound socket", directionForIdentity(higher, lowerID))
	}
}

// A seed's proof is dropped when a later dial of it does not finish the
// handshake and admission, and it counts only while that identity is connected.
func TestSeedProofNeedsALaterDialToStandAndALiveConnection(t *testing.T) {
	m := NewManager(ManagerConfig{})
	m.noteSeedDial("wss://seed.example/mesh", "02aa", true)
	if got := m.seedProvenPeers(map[string]struct{}{}); len(got) != 0 {
		t.Fatalf("an identity that is not connected counted: %+v", got)
	}
	if got := m.seedProvenPeers(map[string]struct{}{"02aa": {}}); len(got) != 1 || !got[0].Outbound || got[0].Endpoint != "wss://seed.example/mesh" {
		t.Fatalf("connected proven identity = %+v", got)
	}
	m.noteSeedDial("wss://seed.example/mesh", "02bb", false)
	if got := m.seedProvenPeers(map[string]struct{}{"02aa": {}, "02bb": {}}); len(got) != 0 {
		t.Fatalf("a failed dial kept the old proof: %+v", got)
	}
}

// A seed that answers with an identity this node refuses proves nothing.
func TestRefusedSeedDialProvesNothing(t *testing.T) {
	walletA, _ := newIdentity(t)
	walletB, _ := newIdentity(t)
	mgrB := newAllowlistTestManager(t, "seed-proof-b", walletB, nil)
	ts := httptest.NewServer(mgrB.MeshHandler())
	defer ts.Close()
	mgrA := newAllowlistTestManager(t, "seed-proof-a", walletA, []string{strangerHex})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { mgrA.ConnectSeedWithReconnect(ctx, websocketURL(ts.URL), 40*time.Millisecond); close(done) }()
	time.Sleep(400 * time.Millisecond)
	cancel()
	<-done
	mgrA.seedProof.mu.Lock()
	defer mgrA.seedProof.mu.Unlock()
	if len(mgrA.seedProof.ids) != 0 {
		t.Fatalf("a refused seed dial proved %v", mgrA.seedProof.ids)
	}
}
