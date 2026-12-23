package gossip

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// A mesh closed with an empty allowed_peers list admits nobody, so no
// connected non-member may receive private-home records or copies, even one
// that is admitted, capable and has applied the claim.
func TestPrivateHomeSendsExcludeNonMembersOfAnEmptyClosedRoster(t *testing.T) {
	// The open case is the control: the same peer is selected when the mesh is
	// not closed, so the closed case's empty result is the roster rule alone.
	for _, closed := range []bool{true, false} {
		want := 0
		if !closed {
			want = 1
		}
		t.Run(map[bool]string{true: "closed", false: "open"}[closed], func(t *testing.T) {
			privateHomeSendsToNonMember(t, closed, want)
		})
	}
}

func privateHomeSendsToNonMember(t *testing.T, closed bool, want int) {
	t.Helper()
	selfKey, _ := ec.NewPrivateKey()
	outsiderKey, _ := ec.NewPrivateKey()
	memberKey, _ := ec.NewPrivateKey()
	manager := NewManager(ManagerConfig{IdentityKey: selfKey, Closed: closed}) // allowed_peers empty
	t.Cleanup(manager.Stop)
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	outsider := hex.EncodeToString(outsiderKey.PubKey().Compressed())
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 10, MaxTTL: 3600, AllowedHomes: []string{outsider, hex.EncodeToString(selfKey.PubKey().Compressed())},
	})
	manager.SetMsgStore(store)
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry})
	record := signedGossipHomeRecord(t, memberKey, []string{outsider}, time.Now().UnixMilli())
	if err := registry.Apply(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	manager.peers[outsider] = &MeshPeer{
		Peer: &auth.Peer{}, IdentityPK: outsiderKey.PubKey(), admitted: true,
		privateHomeVersion: privateHomeProtocolVersion, appliedHomeClaims: map[string]int64{record.Member: record.IssuedAt},
	}
	if got := manager.snapshotAllowedPeers("", nil, false); len(got) != want {
		t.Fatalf("home records reach %d peers, want %d", len(got), want)
	}
	if got := manager.snapshotAllowedPeers("", nil, true); len(got) != want {
		t.Fatalf("capable-only snapshot reaches %d peers, want %d", len(got), want)
	}
	if got := manager.selectedForwardPeers(record.Member, ""); len(got) != want {
		t.Fatalf("private mail reaches %d peers, want %d", len(got), want)
	}
}
