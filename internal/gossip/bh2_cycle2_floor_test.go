package gossip

import (
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// closedHomeWithPublicClass builds a closed node whose allowed peers include
// a public-class co-home and connects that co-home. A class peer is
// receive-only, so its HomeStatus is dropped on receipt (allowClassReceive)
// and its version stays 0; the fixture sets the acknowledging version itself,
// so that the debt rule, not the missing status, is what the test exercises.
// The third home is named in records but never connected.
func closedHomeWithPublicClass(t *testing.T) (closed, public *backupHomeMeshNode, thirdID string) {
	t.Helper()
	keys := backupHomeKeys(t, 3)
	closedID := hex.EncodeToString(keys[0].PubKey().Compressed())
	publicID := hex.EncodeToString(keys[1].PubKey().Compressed())
	thirdID = hex.EncodeToString(keys[2].PubKey().Compressed())
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowedHomes: []string{closedID, publicID, thirdID}, OwnIdentity: closedID,
	})
	manager := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], AllowedPeers: []string{publicID, thirdID},
		Classes: []PeerClass{{Name: "public", Peers: []string{publicID}, Exposure: "public"}},
	})
	manager.SetMsgStore(store)
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry})
	t.Cleanup(func() {
		manager.Stop()
		_ = store.Close()
	})
	closed = &backupHomeMeshNode{key: keys[0], identity: closedID, store: store, registry: registry, manager: manager}
	public = newBackupHomeMeshNode(t, keys[1], 0)
	server := httptest.NewServer(manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, public, server)
	waitForBackupPeerState(t, manager, publicID, true)
	manager.mu.Lock()
	manager.peers[publicID].privateHomeVersion = privateHomeCopyAckVersion
	manager.mu.Unlock()
	return closed, public, thirdID
}

func protectedSetupItem(t *testing.T, owner, id string, floor envelope.EgressFloor) HomeCopyItem {
	t.Helper()
	setup := capbox.HomeSetupCopy{ID: id, Kind: capbox.KindQueue, Owner: owner, Version: 1, EgressFloor: floor}
	raw, err := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: floor})
	if err != nil {
		t.Fatal(err)
	}
	return HomeCopyItem{Family: HomeCopyQueueSetup, Data: raw}
}

// D8: a protected item records no debt for a public-class co-home, on the
// first copy, on a forward and in a catch-up.
func TestProtectedItemRecordsNoDebtForPublicClassHome(t *testing.T) {
	closed, public, thirdID := closedHomeWithPublicClass(t)
	owner := backupHomeKeys(t, 1)[0]
	record := applyBackupClaim(t, closed, owner, []string{closed.identity, public.identity, thirdID})
	protected := envelope.EgressMembersOnly

	closed.manager.broadcastCapboxHomeItem(record.Member, record.Homes, protected,
		protectedSetupItem(t, record.Member, "first-copy", protected))
	closed.manager.forwardAppliedHomeCopy(closed.manager.messagingPolicySnapshot(), thirdID, record.Member,
		protected, protectedSetupItem(t, record.Member, "forwarded", protected))
	copy := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "protected-copy", Sender: closed.identity, Recipient: record.Member,
		MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}, AttestedBy: "local", EgressFloor: protected}
	if _, err := closed.store.DeliverHomeMessageCopy(copy); err != nil {
		t.Fatal(err)
	}
	closed.manager.ResyncPrivateHomes()

	if got := homeCopyDebtItems(closed.manager, public.identity); got != 0 {
		t.Fatalf("debt items recorded for the public-class co-home = %d, want 0", got)
	}
	if closed.manager.homeCopyAckForPeer(public.identity) {
		t.Fatal("the public-class co-home is owed a protected item")
	}
}

// D8 (F6 failing input): on an open mesh an unclassified co-home is a public
// destination. A setup that arrives protected is stored and withheld from it,
// and it records no debt toward it either, so nothing is retried forever.
func TestProtectedForwardRecordsNoDebtForOpenCoHome(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	b := newBH2HomeNode(t, 1, keys)
	c := newBH2HomeNode(t, 2, keys)
	sourceID := hex.EncodeToString(keys[0].PubKey().Compressed())
	record := signedExpiringHomeRecord(t, keys[3], sortedHomes(sourceID, b.identity, c.identity),
		time.Now(), time.Now().Add(time.Hour))
	frames := countHomeFrames(b.manager)
	connectBH2Pair(t, b, c, record)
	waitForHomeVersion(t, b.manager, c.identity, privateHomeCopyAckVersion)

	raw, err := json.Marshal(homeSetupWire{Setup: liveQueueSetup(t, record.Member), EgressFloor: envelope.EgressMembersOnly})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{{Family: HomeCopyQueueSetup, Data: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.manager.onHomeCopy(sourceID, payload); err != nil {
		t.Fatal(err)
	}
	if queues, err := b.boxes.List(record.Member); err != nil || len(queues) != 1 {
		t.Fatalf("the receiving home did not store the protected setup: %+v err=%v", queues, err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := frames.count(c.identity, string(MsgHomeCopy)); got != 0 {
		t.Fatalf("protected setup forwarded to the open co-home in %d frames, want 0", got)
	}
	if got := homeCopyDebtItems(b.manager, c.identity); got != 0 {
		t.Fatalf("debt items recorded for the open co-home = %d, want 0", got)
	}
	if b.manager.homeCopyAckForPeer(c.identity) {
		t.Fatal("the open co-home is owed a protected item")
	}
}

// liveQueueSetup returns the setup snapshot a scratch home emits when owner
// creates a queue, so a simulated co-home can send a valid copy.
func liveQueueSetup(t *testing.T, owner string) capbox.HomeSetupCopy {
	t.Helper()
	source, err := capbox.Open(t.TempDir(), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = source.Close() })
	var setup capbox.HomeSetupCopy
	source.SetHomeHook(func(event capbox.HomeEvent) {
		if event.Setup != nil {
			setup = *event.Setup
		}
	})
	if _, _, err := source.Create(owner, capbox.QueueOptions{}); err != nil {
		t.Fatal(err)
	}
	if setup.ID == "" {
		t.Fatal("the scratch home emitted no setup snapshot")
	}
	return setup
}
