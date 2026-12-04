package gossip

import (
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-sdk/auth"
)

func TestBH1BackupHomeConnectionsRotatePastUnrelatedOwners(t *testing.T) {
	keys := backupHomeKeys(t, 35)
	self := hex.EncodeToString(keys[0].PubKey().Compressed())
	manager := NewManager(ManagerConfig{IdentityKey: keys[0], PeerExchange: true})
	manager.SetMessagingPolicy(MessagingPolicy{TargetedHomes: true, BackupHomePeers: 32})
	now := time.Now()
	manager.pex.mu.Lock()
	for _, key := range keys[1:] {
		identity := hex.EncodeToString(key.PubKey().Compressed())
		manager.pex.candidates[identity] = &peerCandidate{
			Identity: identity, URL: "wss://node.invalid/mesh", AdvertisedAt: now,
		}
	}
	manager.pex.mu.Unlock()
	for owner := 0; owner < 16; owner++ {
		first := hex.EncodeToString(keys[1+owner*2].PubKey().Compressed())
		second := hex.EncodeToString(keys[2+owner*2].PubKey().Compressed())
		manager.markHomeOwed(fmt.Sprintf("owner-%02d", owner), []string{self, first, second}, envelope.EgressPublicOK)
	}
	if got := len(manager.backupHomePeerSnapshot()); got != 32 {
		t.Fatalf("initial selected co-homes = %d, want 32", got)
	}

	laterPeer := hex.EncodeToString(keys[33].PubKey().Compressed())
	manager.markHomeOwed("owner-later", []string{self, laterPeer}, envelope.EgressPublicOK)
	if selected := manager.backupHomePeerSnapshot(); len(selected) != 32 {
		t.Fatalf("selected co-homes after later owner = %d, want cap 32", len(selected))
	} else if _, ok := selected[laterPeer]; !ok {
		t.Fatal("later owner's first slot waited behind another owner's second slot")
	}
	for peer := range manager.backupHomePeerSnapshot() {
		manager.clearHomeOwed(peer)
	}
	selected := manager.backupHomePeerSnapshot()
	if len(selected) != 1 {
		t.Fatalf("next fair rotation selected %d co-homes, want the one displaced older debt", len(selected))
	}
	for peer := range selected {
		manager.clearHomeOwed(peer)
	}
	if got := len(manager.backupHomePeerSnapshot()); got != 0 {
		t.Fatalf("owners with nothing owed retained %d slots", got)
	}
}

func TestBH1OrdinaryConnectedCoHomeDoesNotConsumeOnDemandSlot(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	manager := NewManager(ManagerConfig{IdentityKey: keys[0]})
	t.Cleanup(manager.Stop)
	peer := hex.EncodeToString(keys[1].PubKey().Compressed())
	manager.mu.Lock()
	manager.peers[peer] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: keys[1].PubKey(), admitted: true}
	manager.mu.Unlock()
	manager.markHomeOwed(
		hex.EncodeToString(keys[2].PubKey().Compressed()),
		[]string{manager.ownIdentity(), peer},
		envelope.EgressPublicOK,
	)
	if selected := manager.backupHomePeerSnapshot(); len(selected) != 0 {
		t.Fatalf("ordinary connected co-home consumed on-demand slot: %v", selected)
	}
}

func TestBH1BackupHomeSelectionIsRoundRobinAcrossOwners(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	manager := NewManager(ManagerConfig{IdentityKey: keys[0], PeerExchange: true})
	manager.SetMessagingPolicy(MessagingPolicy{TargetedHomes: true, BackupHomePeers: 2})
	self := hex.EncodeToString(keys[0].PubKey().Compressed())
	first := hex.EncodeToString(keys[1].PubKey().Compressed())
	second := hex.EncodeToString(keys[2].PubKey().Compressed())
	other := hex.EncodeToString(keys[3].PubKey().Compressed())
	manager.pex.mu.Lock()
	for _, identity := range []string{first, second, other} {
		manager.pex.candidates[identity] = &peerCandidate{
			Identity: identity, URL: "wss://node.invalid/mesh", AdvertisedAt: time.Now(),
		}
	}
	manager.pex.mu.Unlock()
	manager.markHomeOwed("owner-a", []string{self, first, second}, envelope.EgressPublicOK)
	manager.markHomeOwed("owner-b", []string{self, other}, envelope.EgressPublicOK)
	selected := manager.backupHomePeerSnapshot()
	if _, ok := selected[other]; !ok {
		t.Fatalf("owner-a received a second slot while owner-b waited: %#v", selected)
	}
}
