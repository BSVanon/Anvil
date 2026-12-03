package api

import (
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func newBRC31CapsIdentity(t *testing.T) *ec.PublicKey {
	t.Helper()
	key, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key.PubKey()
}

func addCapsSession(t *testing.T, manager *brc31SessionManager, source, nonce string, identity *ec.PublicKey, pending bool) *auth.PeerSession {
	t.Helper()
	peerNonce := nonce + "-peer"
	manager.bindInitialSource(identity, peerNonce, source)
	session := &auth.PeerSession{SessionNonce: nonce, PeerNonce: peerNonce, PeerIdentityKey: identity, IsAuthenticated: !pending}
	if err := manager.AddSession(session); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestBRC31DefaultPerSourceIsATenthOfTheNodeCap(t *testing.T) {
	for _, test := range []struct{ max, want int }{{100_000, 10_000}, {1_000, 100}, {10, 1}, {5, 1}, {1, 1}} {
		if got := brc31DefaultPerSource(test.max); got != test.want {
			t.Fatalf("default per-source cap for %d = %d, want %d", test.max, got, test.want)
		}
		manager := newBRC31SessionManager(time.Hour, test.max)
		if manager.maxSessionsPerSource != test.want {
			t.Fatalf("manager for %d holds %d per source, want %d", test.max, manager.maxSessionsPerSource, test.want)
		}
		manager.Close()
	}
	manager := newBRC31SessionManager(time.Hour, 1_000, 400)
	defer manager.Close()
	if manager.maxSessionsPerSource != 400 {
		t.Fatalf("an explicit per-source cap = %d, want 400", manager.maxSessionsPerSource)
	}
}

// A client that fills several sources of its own to the per-source cap must
// not push another source's session out at the node's cap: the largest source
// gives up its own session.
func TestBRC31NodeCapTakesFromTheLargestSource(t *testing.T) {
	manager := newBRC31SessionManager(time.Hour, 20, 10)
	t.Cleanup(manager.Close)
	victim := addCapsSession(t, manager, "victim-source", "victim", newBRC31CapsIdentity(t), false)
	var flooder []*auth.PeerSession
	for i := range 9 {
		flooder = append(flooder, addCapsSession(t, manager, "flood-a", fmt.Sprintf("a-%d", i), newBRC31CapsIdentity(t), false))
	}
	for i := range 10 {
		flooder = append(flooder, addCapsSession(t, manager, "flood-b", fmt.Sprintf("b-%d", i), newBRC31CapsIdentity(t), false))
	}
	if sessions, _ := manager.sizes(); sessions != 20 {
		t.Fatalf("manager holds %d sessions, want 20", sessions)
	}
	for i := range 10 {
		// A third source pushes the node past its cap each time.
		addCapsSession(t, manager, fmt.Sprintf("flood-c-%d", i), fmt.Sprintf("c-%d", i), newBRC31CapsIdentity(t), false)
		if !manager.HasSession(victim.SessionNonce) {
			t.Fatalf("a smaller source's session was removed after %d adds at the node cap", i+1)
		}
	}
	if got := manager.sourceSize("victim-source"); got != 1 {
		t.Fatalf("victim source holds %d sessions, want 1", got)
	}
	if got := manager.sourceSize("flood-a") + manager.sourceSize("flood-b"); got >= 19 {
		t.Fatalf("largest sources hold %d sessions, want them to have given some up", got)
	}
	if manager.largest.Len() != len(manager.sources) || manager.unprovenSources.Len() != len(manager.sources) {
		t.Fatalf("source heaps hold %d and %d sources, manager %d", manager.largest.Len(), manager.unprovenSources.Len(), len(manager.sources))
	}
}
