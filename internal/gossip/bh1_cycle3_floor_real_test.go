package gossip

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBH1Cycle3EveryHomeFamilyKeepsFloorOnRealRelayPath(t *testing.T) {
	keys := backupHomeKeys(t, 10)
	a := newCycle3ClosedFloorNode(t, keys[0], keys[1], keys[2])
	b := newBackupHomeMeshNode(t, keys[1], 100)
	sourceC := newBackupHomeMeshNode(t, keys[2], 100)
	sender := newBackupHomeMeshNode(t, keys[3], 100)
	serverA := httptest.NewServer(a.manager.MeshHandler())
	t.Cleanup(serverA.Close)
	connectBackupNode(t, b, serverA)
	connectBackupNode(t, sourceC, serverA)

	homes := []string{a.identity, b.identity, sourceC.identity}
	sort.Strings(homes)
	owners := keys[4:9]
	now := time.Now().UnixMilli()
	records := make([]messaging.PrivateHomeRecord, len(owners))
	for i, owner := range owners {
		records[i] = signedGossipHomeRecord(t, owner, homes, now+int64(i))
		if err := sourceC.registry.Apply(context.Background(), records[i]); err != nil {
			t.Fatal(err)
		}
		sourceC.manager.BroadcastHomeRecord(records[i])
		waitForPrivateHomeClaim(t, a.registry, records[i].Member)
		waitForPrivateHomeClaim(t, b.registry, records[i].Member)
	}
	recordOwner, copyOwner, ackOwner := records[0], records[1], records[2]
	releaseOwner, revokeOwner := records[3], records[4]

	serverSource := httptest.NewServer(sourceC.manager.MeshHandler())
	t.Cleanup(serverSource.Close)
	connectBackupNode(t, sender, serverSource)
	waitForMesh(t, 5*time.Second, func() bool { return sender.manager.ForwardTargetCount("unknown") == 1 })
	messageSender := hex.EncodeToString(keys[9].PubKey().Compressed())
	for _, message := range []*messaging.Message{
		{MessageID: "cycle3-floor-copy", Sender: messageSender, Recipient: copyOwner.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix()},
		{MessageID: "cycle3-floor-ack", Sender: messageSender, Recipient: ackOwner.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix()},
	} {
		if sent := sender.manager.ForwardMessage(message); sent != 1 {
			t.Fatalf("message %s sent to %d peers, want source home", message.MessageID, sent)
		}
		waitForCycle3StoredMessages(t, sourceC.store, message.Recipient, 1)
	}

	sourceC.manager.Stop()
	waitForBackupPeerState(t, a.manager, sourceC.identity, false)
	sourceC.restartManager(t)
	connectBackupNode(t, sourceC, serverA)
	waitForCycle3StoredMessages(t, a.store, copyOwner.Member, 1)
	waitForCycle3StoredMessages(t, a.store, ackOwner.Member, 1)
	reconnectCycle3FloorNode(t, b, a, serverA)
	waitForCycle3StoredMessages(t, b.store, copyOwner.Member, 1)
	waitForCycle3StoredMessages(t, b.store, ackOwner.Member, 1)

	_, entries, err := sourceC.store.AcknowledgeEntries(ackOwner.Member, []string{"cycle3-floor-ack"}, sourceC.identity)
	if err != nil {
		t.Fatal(err)
	}
	sourceC.manager.BroadcastHomeAck(ackOwner.Member, entries)
	waitForCycle3Acknowledgement(t, a.store, ackOwner.Member)
	reconnectCycle3FloorNode(t, b, a, serverA)
	waitForCycle3Acknowledgement(t, b.store, ackOwner.Member)

	release := signedBH1HomeRelease(t, owners[3], releaseOwner.IssuedAt+10)
	if err := sourceC.registry.Apply(context.Background(), release); err != nil {
		t.Fatal(err)
	}
	sourceC.manager.BroadcastHomeRecord(release)
	changed, err := sourceC.registry.ApplyRevocationWithFloor(
		revokeOwner.Member, revokeOwner.IssuedAt, envelope.EgressPublicOK,
	)
	if err != nil || !changed {
		t.Fatalf("source revocation changed=%t err=%v", changed, err)
	}
	sourceC.manager.BroadcastHomeRevoke(revokeOwner.Member, revokeOwner.IssuedAt)
	waitForCycle3RecordKind(t, b.registry, releaseOwner.Member, messaging.PrivateHomeRelease)
	waitForCycle3Revocation(t, b.registry, revokeOwner.Member)
	waitForCycle3AppliedFloor(t, b.manager, a.identity, recordOwner.Member)

	sourceC.manager.Stop()
	waitForBackupPeerState(t, a.manager, sourceC.identity, false)
	publicC := newBackupHomeMeshNode(t, keys[2], 100)
	var protectedFrames atomic.Int32
	b.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		if identity == publicC.identity && protectedHomeFrame(payload) {
			protectedFrames.Add(1)
		}
	}
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, publicC, serverB)
	waitForCycle3CatchUpDone(t, b.manager, publicC.identity)

	if got := protectedFrames.Load(); got != 0 {
		t.Fatalf("public home captured %d protected family frames", got)
	}
	storedRecords, err := publicC.registry.Records()
	if err != nil || len(storedRecords) != 0 {
		t.Fatalf("public home records = %d, err=%v", len(storedRecords), err)
	}
	if countCycle3Revocations(t, publicC.registry) != 0 {
		t.Fatal("public home stored protected revocation")
	}
	if messages, err := publicC.store.List(copyOwner.Member, "inbox"); err != nil || len(messages) != 0 {
		t.Fatalf("public home copies = %d, err=%v", len(messages), err)
	}
	if countCycle3Acknowledgements(t, publicC.store, ackOwner.Member, publicC.identity) != 0 {
		t.Fatal("public home stored protected acknowledgement")
	}
	publicC.manager.mu.RLock()
	peer := publicC.manager.peers[b.identity]
	for _, record := range records[:3] {
		if peer != nil && peer.appliedHomeClaims[record.Member] != 0 {
			publicC.manager.mu.RUnlock()
			t.Fatalf("public home stored protected applied status for %s", truncate(record.Member))
		}
	}
	publicC.manager.mu.RUnlock()
}

func newCycle3ClosedFloorNode(t *testing.T, self, openRelay, closedSource *ec.PrivateKey) *backupHomeMeshNode {
	t.Helper()
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600, MaxInboxMessages: 100})
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(self.PubKey().Compressed())
	allowed := []string{hex.EncodeToString(openRelay.PubKey().Compressed()), hex.EncodeToString(closedSource.PubKey().Compressed())}
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowedHomes: append([]string{identity}, allowed...), OwnIdentity: identity,
	})
	manager := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, self), IdentityKey: self, AllowedPeers: allowed,
	})
	manager.SetMsgStore(store)
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry})
	t.Cleanup(func() {
		manager.Stop()
		_ = store.Close()
	})
	return &backupHomeMeshNode{key: self, identity: identity, store: store, registry: registry, manager: manager}
}

func reconnectCycle3FloorNode(t *testing.T, node, remote *backupHomeMeshNode, server *httptest.Server) {
	t.Helper()
	node.manager.Stop()
	waitForBackupPeerState(t, remote.manager, node.identity, false)
	node.restartManager(t)
	connectBackupNode(t, node, server)
}

func waitForCycle3Acknowledgement(t *testing.T, store *messaging.Store, recipient string) {
	t.Helper()
	waitForMesh(t, 5*time.Second, func() bool {
		return countCycle3Acknowledgements(t, store, recipient, "") > 0
	})
}

func countCycle3Acknowledgements(t *testing.T, store *messaging.Store, recipient, localIdentity string) int {
	t.Helper()
	count := 0
	if err := store.ForEachAcknowledgementPage(recipient, 20, localIdentity, func(entries []string) error {
		count += len(entries)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

func waitForCycle3RecordKind(t *testing.T, registry *messaging.PrivateHomeStore, member, kind string) {
	t.Helper()
	waitForMesh(t, 5*time.Second, func() bool {
		for _, record := range mustCycle3Records(t, registry) {
			if record.Member == member && record.Kind == kind {
				return true
			}
		}
		return false
	})
}

func mustCycle3Records(t *testing.T, registry *messaging.PrivateHomeStore) []messaging.PrivateHomeRecord {
	t.Helper()
	records, err := registry.Records()
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func waitForCycle3Revocation(t *testing.T, registry *messaging.PrivateHomeStore, member string) {
	t.Helper()
	waitForMesh(t, 5*time.Second, func() bool {
		found := false
		_ = registry.ForEachRevocationPage(20, func(items []messaging.PrivateHomeRevocation) error {
			for _, item := range items {
				found = found || item.Member == member
			}
			return nil
		})
		return found
	})
}

func countCycle3Revocations(t *testing.T, registry *messaging.PrivateHomeStore) int {
	t.Helper()
	count := 0
	if err := registry.ForEachRevocationPage(20, func(items []messaging.PrivateHomeRevocation) error {
		count += len(items)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

func waitForCycle3AppliedFloor(t *testing.T, manager *Manager, peerIdentity, member string) {
	t.Helper()
	waitForMesh(t, 5*time.Second, func() bool {
		manager.mu.RLock()
		defer manager.mu.RUnlock()
		peer := manager.peers[peerIdentity]
		return peer != nil && peer.appliedHomeFloors[member] == envelope.EgressMembersOnly
	})
}

func waitForCycle3CatchUpDone(t *testing.T, manager *Manager, identity string) {
	t.Helper()
	waitForMesh(t, 5*time.Second, func() bool {
		manager.mu.RLock()
		peer := manager.peers[identity]
		started := peer != nil && peer.privateHomeCatchUpStarted
		manager.mu.RUnlock()
		manager.homeWorkerMu.Lock()
		defer manager.homeWorkerMu.Unlock()
		return started && manager.homeWorkers[identity] == nil
	})
}
