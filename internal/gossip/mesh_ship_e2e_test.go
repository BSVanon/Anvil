package gossip

import (
	"encoding/hex"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/overlay"
	"github.com/BSVanon/Anvil/pkg/brc"
)

func TestNodeNamePropagatesViaSHIPSync(t *testing.T) {
	testSHIPSyncSeed(t, "open-origin", true)
}

func TestNodeNamePropagatesViaSHIPSyncFromDiscovery(t *testing.T) {
	testSHIPSyncSeed(t, "discovery", true)
}

func TestMemberSHIPDoesNotPropagateToOpenPeer(t *testing.T) {
	testSHIPSyncSeed(t, "member-origin", false)
}

func testSHIPSyncSeed(t *testing.T, seedKind string, want bool) {
	t.Helper()
	dirOverlayA, _ := os.MkdirTemp("", "overlay-a-*")
	t.Cleanup(func() { os.RemoveAll(dirOverlayA) })
	overlayA, err := overlay.NewDirectory(dirOverlayA)
	if err != nil {
		t.Fatal(err)
	}
	defer overlayA.Close()
	dirOverlayB, _ := os.MkdirTemp("", "overlay-b-*")
	t.Cleanup(func() { os.RemoveAll(dirOverlayB) })
	overlayB, err := overlay.NewDirectory(dirOverlayB)
	if err != nil {
		t.Fatal(err)
	}
	defer overlayB.Close()

	entryKey, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	testIdentity := hex.EncodeToString(entryKey.PubKey().Compressed())
	testDomain, testNodeName, testTopic := "primary.example:8080", "primary", "topic:main"
	var seedErr error
	switch seedKind {
	case "open-origin":
		seedErr = overlayA.AddSHIPPeerFromGossipOrigin(testIdentity, testDomain, testNodeName, "0.3.0", testTopic, envelope.OpenOrigin())
	case "member-origin":
		seedErr = overlayA.AddSHIPPeerFromGossipOrigin(testIdentity, testDomain, testNodeName, "0.3.0", testTopic, envelope.MemberOrigin())
	case "discovery":
		var script []byte
		script, _, seedErr = brc.BuildSHIPScript(entryKey, testDomain, testTopic)
		if seedErr == nil {
			seedErr = overlayA.AddSHIPPeer(&overlay.PeerEntry{
				IdentityPub: testIdentity, Domain: testDomain, NodeName: testNodeName,
				Version: "0.3.0", Topic: testTopic, TxID: "discovery",
			}, script)
		}
	default:
		t.Fatalf("unknown SHIP seed kind %q", seedKind)
	}
	if seedErr != nil {
		t.Fatalf("seed overlay A: %v", seedErr)
	}

	dirB, _ := os.MkdirTemp("", "mesh-ship-b-*")
	t.Cleanup(func() { os.RemoveAll(dirB) })
	storeB, err := envelope.NewStore(dirB, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer storeB.Close()
	mgrB := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWalletForRandomKey(t), Store: storeB,
		LocalInterests: []string{"topic:"}, MaxSeen: 100, OverlayDir: overlayB,
	})
	defer mgrB.Stop()
	ts := httptest.NewServer(mgrB.MeshHandler())
	defer ts.Close()

	dirA, _ := os.MkdirTemp("", "mesh-ship-a-*")
	t.Cleanup(func() { os.RemoveAll(dirA) })
	storeA, err := envelope.NewStore(dirA, 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	defer storeA.Close()
	mgrA := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWalletForRandomKey(t), Store: storeA,
		LocalInterests: []string{"topic:"}, MaxSeen: 100, OverlayDir: overlayA,
	})
	defer mgrA.Stop()
	if err := mgrA.ConnectPeer(t.Context(), "ws"+ts.URL[len("http"):]); err != nil {
		t.Fatalf("ConnectPeer: %v", err)
	}
	time.Sleep(time.Second)

	peers, err := overlayB.LookupSHIPByTopic(testTopic)
	if err != nil {
		t.Fatalf("LookupSHIPByTopic: %v", err)
	}
	if !want {
		if len(peers) != 0 {
			t.Fatalf("receiver got protected SHIP entries: %+v", peers)
		}
		return
	}
	if len(peers) == 0 {
		t.Fatal("receiver overlay directory has no SHIP peers — SHIP sync did not propagate")
	}
	for _, peer := range peers {
		if peer.IdentityPub == testIdentity {
			if peer.NodeName != testNodeName {
				t.Fatalf("node_name mismatch: expected %q, got %q", testNodeName, peer.NodeName)
			}
			if peer.Domain != testDomain {
				t.Fatalf("domain mismatch: expected %q, got %q", testDomain, peer.Domain)
			}
			if peer.Version != "0.3.0" {
				t.Fatalf("version mismatch: expected %q, got %q", "0.3.0", peer.Version)
			}
			t.Logf("node_name %q + version %q propagated via SHIP sync", testNodeName, peer.Version)
			return
		}
	}
	t.Fatalf("expected SHIP identity %s not found in %d entries", testIdentity[:16], len(peers))
}
