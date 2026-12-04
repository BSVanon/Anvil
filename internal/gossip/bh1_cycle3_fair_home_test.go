package gossip

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBH1Cycle3ConnectedHomesJoinOwnerFairRotation(t *testing.T) {
	allowLoopbackExchangeDial.Store(true)
	t.Cleanup(func() { allowLoopbackExchangeDial.Store(false) })
	oldDialInterval := peerExchangeDialInterval
	peerExchangeDialInterval = 10 * time.Millisecond
	t.Cleanup(func() { peerExchangeDialInterval = oldDialInterval })

	keys := backupHomeKeys(t, 54)
	hub := newCycle3FairHub(t, keys[0])
	relay := newBackupHomeMeshNode(t, keys[1], 100)
	hubServer := httptest.NewServer(hub.manager.MeshHandler())
	t.Cleanup(hubServer.Close)
	connectBackupNode(t, relay, hubServer)
	waitForMesh(t, 5*time.Second, func() bool { return relay.manager.ForwardTargetCount("unknown") == 1 })

	owners := keys[2:18]
	homeKeys := keys[18:50]
	homes := make([]*backupHomeMeshNode, 0, len(homeKeys))
	oldHomeIDs := make(map[string]struct{}, len(homeKeys))
	records := make([]messaging.PrivateHomeRecord, 0, len(owners))
	for i, owner := range owners {
		first := newBackupHomeMeshNode(t, homeKeys[i*2], 100)
		second := newBackupHomeMeshNode(t, homeKeys[i*2+1], 100)
		homes = append(homes, first, second)
		oldHomeIDs[first.identity] = struct{}{}
		oldHomeIDs[second.identity] = struct{}{}
		connectBackupNode(t, first, hubServer)
		record := applyBackupClaim(t, first, owner, []string{hub.identity, first.identity, second.identity})
		waitForPrivateHomeClaim(t, hub.registry, record.Member)
		records = append(records, record)
		first.manager.Stop()
		waitForBackupPeerState(t, hub.manager, first.identity, false)
		first.restartManager(t)
	}

	sender := hex.EncodeToString(keys[50].PubKey().Compressed())
	for i, record := range records {
		message := &messaging.Message{
			MessageID: fmt.Sprintf("cycle3-old-owner-%02d", i), Sender: sender, Recipient: record.Member,
			MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
		}
		if sent := relay.manager.ForwardMessage(message); sent != 1 {
			t.Fatalf("old owner %d message sent to %d peers, want hub", i, sent)
		}
		waitForCycle3StoredMessages(t, hub.store, record.Member, 1)
	}

	blocked := make(chan struct{}, len(homes))
	releaseOld := make(chan struct{})
	var blockedCount atomic.Int32
	hub.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		if _, oldHome := oldHomeIDs[identity]; !oldHome {
			return
		}
		frame, err := Decode(payload)
		if err != nil || frame.Type != MsgHomeClaim {
			return
		}
		if blockedCount.Add(1) <= int32(len(homes)) {
			blocked <- struct{}{}
			<-releaseOld
		}
	}
	released := false
	defer func() {
		if !released {
			close(releaseOld)
		}
	}()

	now := time.Now()
	for _, home := range homes {
		server := httptest.NewServer(home.manager.MeshHandler())
		t.Cleanup(server.Close)
		addCycle3PeerCandidate(hub.manager, home.identity, websocketURL(server.URL), now)
	}
	dialCtx, cancelDials := context.WithCancel(t.Context())
	t.Cleanup(cancelDials)
	go hub.manager.RunPeerExchange(dialCtx)
	for range homes {
		select {
		case <-blocked:
		case <-time.After(10 * time.Second):
			t.Fatalf("connected and blocked catch-ups = %d, want %d", blockedCount.Load(), len(homes))
		}
	}
	if got := len(hub.manager.backupHomePeerSnapshot()); got != 32 {
		t.Fatalf("initial retained co-homes = %d, want 32", got)
	}

	later := newBackupHomeMeshNode(t, keys[51], 100)
	connectBackupNode(t, later, hubServer)
	laterRecord := applyBackupClaim(t, later, keys[52], []string{hub.identity, later.identity})
	waitForPrivateHomeClaim(t, hub.registry, laterRecord.Member)
	later.manager.Stop()
	waitForBackupPeerState(t, hub.manager, later.identity, false)
	later.restartManager(t)
	laterServer := httptest.NewServer(later.manager.MeshHandler())
	t.Cleanup(laterServer.Close)
	addCycle3PeerCandidate(hub.manager, later.identity, websocketURL(laterServer.URL), time.Now())

	laterMessage := &messaging.Message{
		MessageID: "cycle3-later-owner", Sender: hex.EncodeToString(keys[53].PubKey().Compressed()),
		Recipient: laterRecord.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}
	if sent := relay.manager.ForwardMessage(laterMessage); sent != 1 {
		t.Fatalf("later message sent to %d peers, want hub", sent)
	}
	waitForCycle3StoredMessages(t, hub.store, laterRecord.Member, 1)
	waitForCycle3StoredMessages(t, later.store, laterRecord.Member, 1)

	close(releaseOld)
	released = true
}

func newCycle3FairHub(t *testing.T, key *ec.PrivateKey) *backupHomeMeshNode {
	t.Helper()
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600, MaxInboxMessages: 100})
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(key.PubKey().Compressed())
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 64, MaxTTL: 3600, AllowAnyHome: true, OwnIdentity: identity,
	})
	manager := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, key), IdentityKey: key, PeerExchange: true, MaxExchangePeers: 32,
	})
	copyTTL := int64(60)
	manager.SetMsgStore(store)
	manager.SetMessagingPolicy(MessagingPolicy{
		PrivateHomes: registry, TargetedHomes: true, BackupHomePeers: 32,
		BackupHomeNewOwnersPerHour: 100, ForwardCopyTTLSeconds: &copyTTL,
		Home: messaging.NewPrivateHomeResolver(registry, identity, messaging.AlwaysUnadvertised),
	})
	t.Cleanup(func() {
		manager.Stop()
		_ = store.Close()
	})
	return &backupHomeMeshNode{key: key, identity: identity, store: store, registry: registry, manager: manager}
}

func addCycle3PeerCandidate(manager *Manager, identity, endpoint string, now time.Time) {
	manager.pex.mu.Lock()
	manager.pex.candidates[identity] = &peerCandidate{
		Identity: identity, URL: endpoint, Floor: envelope.EgressPublicOK, AdvertisedAt: now,
	}
	manager.pex.mu.Unlock()
}
