package gossip

import (
	"fmt"
	"testing"
	"time"
)

// TestAllowPeerSHIPSyncDropsFloodBeyondBucket proves the cap itself: a
// single peer's SHIP sync messages are admitted up to shipSyncBurst, then a
// flood past that is dropped and counted, without needing to wait for any
// refill (the calls below are back to back, so the tiny per-call time-based
// refill is negligible against the whole-token drop threshold).
func TestAllowPeerSHIPSyncDropsFloodBeyondBucket(t *testing.T) {
	m := NewManager(ManagerConfig{})
	const peer = "flood-peer"

	for i := 0; i < int(shipSyncBurst); i++ {
		if !m.allowPeerSHIPSync(peer) {
			t.Fatalf("call %d within burst was dropped, want admitted", i+1)
		}
	}
	if got := m.SHIPSyncDropped(); got != 0 {
		t.Fatalf("SHIPSyncDropped() = %d before exceeding the burst, want 0", got)
	}

	const floodExtra = 25
	for i := 0; i < floodExtra; i++ {
		if m.allowPeerSHIPSync(peer) {
			t.Fatalf("flood call %d past the burst was admitted, want dropped", i+1)
		}
	}
	if got := m.SHIPSyncDropped(); got != floodExtra {
		t.Fatalf("SHIPSyncDropped() = %d, want %d", got, floodExtra)
	}
}

// TestAllowPeerSHIPSyncPerPeerIndependence proves a flooding peer cannot
// affect another peer's own, independent bucket.
func TestAllowPeerSHIPSyncPerPeerIndependence(t *testing.T) {
	m := NewManager(ManagerConfig{})
	const floodPeer = "flood-peer"
	const quietPeer = "quiet-peer"

	for i := 0; i < int(shipSyncBurst)+10; i++ {
		m.allowPeerSHIPSync(floodPeer)
	}
	if got := m.SHIPSyncDropped(); got == 0 {
		t.Fatal("expected floodPeer to have been dropped at least once by now")
	}

	for i := 0; i < int(shipSyncBurst); i++ {
		if !m.allowPeerSHIPSync(quietPeer) {
			t.Fatalf("quietPeer call %d was dropped despite its own untouched bucket", i+1)
		}
	}
}

// TestSHIPFullMeshConvergenceNeverTripsRateLimit drives the same four-node,
// fully interconnected worst case as TestSHIPFullMeshLoopQuiesces
// (ship_forward_e2e_test.go) — every node announcing its own SHIP entry to
// the other three and relaying what it learns — and proves it finishes
// without a single SHIP sync drop on any node. This is this package's
// toughest existing SHIP convergence exercise; a normal new-peer
// full-directory sync is an easier case than this one.
func TestSHIPFullMeshConvergenceNeverTripsRateLimit(t *testing.T) {
	nodes := make([]*shipTestNode, 4)
	for i := range nodes {
		nodes[i] = newSHIPTestNode(t, fmt.Sprintf("node-%d", i))
		if err := nodes[i].directory.AddSHIPPeerFromGossip(
			nodes[i].identity, fmt.Sprintf("node-%d.example", i), fmt.Sprintf("node-%d", i), "3.6.0", "anvil:mainnet",
		); err != nil {
			t.Fatal(err)
		}
	}
	for i := range nodes {
		for j := i + 1; j < len(nodes); j++ {
			connectSHIPNodes(t, nodes[i], nodes[j])
		}
	}
	waitForMesh(t, 3*time.Second, func() bool {
		for _, node := range nodes {
			if node.manager.PeerCount() != 3 {
				return false
			}
		}
		return true
	})
	waitSHIPQuiescent(t, nodes, 2*time.Second, 250*time.Millisecond)

	for i, node := range nodes {
		if got := node.manager.SHIPSyncDropped(); got != 0 {
			t.Fatalf("node-%d: SHIPSyncDropped() = %d, want 0 (shipSyncBurst=%v should cover normal convergence)", i, got, shipSyncBurst)
		}
	}
}
