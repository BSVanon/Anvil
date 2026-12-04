package gossip

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBH1Cycle2UnreachableHomesReleaseSlotsForReachableCopy(t *testing.T) {
	allowLoopbackExchangeDial.Store(true)
	t.Cleanup(func() { allowLoopbackExchangeDial.Store(false) })
	keys := backupHomeKeys(t, 2)
	bID := hex.EncodeToString(keys[0].PubKey().Compressed())
	a := newBackupHomeMeshNode(t, keys[1], 0)
	storeB, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	registryB := messaging.NewPrivateHomeStore(storeB, messaging.PrivateHomeOptions{
		MaxMembers: 64, MaxTTL: 3600, AllowAnyHome: true, OwnIdentity: bID,
	})
	b := &backupHomeMeshNode{key: keys[0], identity: bID, store: storeB, registry: registryB}
	b.manager = NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], PeerExchange: true, MaxExchangePeers: 0,
	})
	copyTTL := int64(60)
	b.manager.SetMsgStore(storeB)
	b.manager.SetMessagingPolicy(MessagingPolicy{
		PrivateHomes: registryB, TargetedHomes: true, BackupHomePeers: 32, BackupHomeNewOwnersPerHour: 64, ForwardCopyTTLSeconds: &copyTTL,
		Home: messaging.NewPrivateHomeResolver(registryB, bID, messaging.AlwaysUnadvertised),
	})
	t.Cleanup(func() {
		b.manager.Stop()
		_ = storeB.Close()
	})

	now := time.Now()
	oldOwners := backupHomeKeys(t, 32)
	unreachable := backupHomeKeys(t, 32)
	for i := range oldOwners {
		oldPeer := hex.EncodeToString(unreachable[i].PubKey().Compressed())
		homes := []string{bID, oldPeer}
		sort.Strings(homes)
		record := signedGossipHomeRecord(t, oldOwners[i], homes, now.UnixMilli()+int64(i))
		sendCycle2OwnerRecords(t, b, oldPeer, []messaging.PrivateHomeRecord{record})
	}

	laterOwner := backupHomeKeys(t, 1)[0]
	laterHomes := []string{a.identity, bID}
	sort.Strings(laterHomes)
	laterRecord := signedGossipHomeRecord(t, laterOwner, laterHomes, now.UnixMilli()+100)
	sendCycle2OwnerRecords(t, b, a.identity, []messaging.PrivateHomeRecord{laterRecord})
	copy := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "cycle2-rotation-copy", Sender: bID, Recipient: laterRecord.Member,
		MessageBox: "inbox", Body: "opaque", Timestamp: now.Unix(),
	}, AttestedBy: "local", EgressFloor: envelope.EgressPublicOK}
	if _, err := storeB.DeliverHomeMessageCopy(copy); err != nil {
		t.Fatal(err)
	}

	serverA := httptest.NewServer(a.manager.MeshHandler())
	t.Cleanup(serverA.Close)
	b.manager.pex.mu.Lock()
	b.manager.pex.candidates[a.identity] = &peerCandidate{
		Identity: a.identity, URL: "ws" + serverA.URL[len("http"):],
		Floor: envelope.EgressPublicOK, AdvertisedAt: now,
	}
	b.manager.pex.mu.Unlock()
	selected := b.manager.exchangeCandidates(now)
	if len(selected) != 1 || selected[0].Identity != a.identity {
		t.Fatalf("reachable later home selection = %+v, want %s", selected, truncate(a.identity))
	}
	dialCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go b.manager.dialExchangeCandidate(dialCtx, selected[0])
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		messages, listErr := a.store.List(laterRecord.Member, "inbox")
		if listErr == nil && len(messages) == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	messages, listErr := a.store.List(laterRecord.Member, "inbox")
	_, hasRecord, recordErr := a.registry.Current(laterRecord.Member)
	_, connectedAtB := b.manager.targetForIdentity(a.identity)
	_, connectedAtA := a.manager.targetForIdentity(b.identity)
	b.manager.pex.mu.Lock()
	candidateState := *b.manager.pex.candidates[a.identity]
	b.manager.pex.mu.Unlock()
	t.Fatalf("reachable home did not receive copy: messages=%d listErr=%v record=%t recordErr=%v connectedB=%t connectedA=%t candidate=%+v", len(messages), listErr, hasRecord, recordErr, connectedAtB, connectedAtA, candidateState)
}
