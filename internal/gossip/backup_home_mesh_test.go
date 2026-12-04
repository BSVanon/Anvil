package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type backupHomeMeshNode struct {
	key      *ec.PrivateKey
	identity string
	store    *messaging.Store
	registry *messaging.PrivateHomeStore
	manager  *Manager
}

func newBackupHomeMeshNode(t *testing.T, key *ec.PrivateKey, inboxLimit int64) *backupHomeMeshNode {
	t.Helper()
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600, MaxInboxMessages: inboxLimit})
	if err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(key.PubKey().Compressed())
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowAnyHome: true,
		OwnIdentity: identity,
	})
	node := &backupHomeMeshNode{key: key, identity: identity, store: store, registry: registry}
	node.restartManager(t)
	t.Cleanup(func() { _ = store.Close() })
	return node
}

func (n *backupHomeMeshNode) restartManager(t *testing.T) {
	t.Helper()
	manager := NewManager(ManagerConfig{Wallet: wallet.NewTestWallet(t, n.key), IdentityKey: n.key, PeerExchange: true, MaxExchangePeers: 8})
	manager.SetMsgStore(n.store)
	copyTTL := int64(1)
	manager.SetMessagingPolicy(MessagingPolicy{
		PrivateHomes: n.registry, TargetedHomes: true, ForwardCopyTTLSeconds: &copyTTL,
		Home: messaging.NewPrivateHomeResolver(n.registry, n.identity, messaging.AlwaysUnadvertised),
	})
	n.manager = manager
	t.Cleanup(func() {
		manager.Stop()
		time.Sleep(50 * time.Millisecond)
	})
}

func backupHomeKeys(t *testing.T, count int) []*ec.PrivateKey {
	t.Helper()
	keys := make([]*ec.PrivateKey, count)
	for i := range keys {
		key, err := ec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = key
	}
	return keys
}

func connectBackupNode(t *testing.T, node *backupHomeMeshNode, server *httptest.Server) {
	t.Helper()
	endpoint := "ws" + server.URL[len("http"):]
	if err := node.manager.ConnectPeer(t.Context(), endpoint); err != nil {
		t.Fatal(err)
	}
}

func waitForBackupPeerState(t *testing.T, manager *Manager, identity string, present bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, ok := manager.targetForIdentity(identity)
		if ok == present {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("peer %s present = %v, want %v", truncate(identity), !present, present)
}

func applyBackupClaim(t *testing.T, node *backupHomeMeshNode, member *ec.PrivateKey, homes []string) messaging.PrivateHomeRecord {
	t.Helper()
	sort.Strings(homes)
	record := signedGossipHomeRecord(t, member, homes, time.Now().UnixMilli())
	if err := node.registry.Apply(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	node.manager.BroadcastHomeRecord(record)
	return record
}

func TestBackupHomeOpenMeshReconnectCopiesAndAcknowledges(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	a := newBackupHomeMeshNode(t, keys[0], 0)
	b := newBackupHomeMeshNode(t, keys[1], 0)
	c := newBackupHomeMeshNode(t, keys[2], 0)
	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)

	var frameMu sync.Mutex
	var thirdFrames []MessageType
	b.manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		if identity != c.identity {
			return
		}
		message, err := Decode(payload)
		if err == nil && (message.Type == MsgHomeClaim || message.Type == MsgHomeCopy) {
			frameMu.Lock()
			thirdFrames = append(thirdFrames, message.Type)
			frameMu.Unlock()
		}
	}
	connectBackupNode(t, a, serverB)
	connectBackupNode(t, c, serverB)

	owner := backupHomeKeys(t, 1)[0]
	record := applyBackupClaim(t, b, owner, []string{a.identity, b.identity})
	waitForPrivateHomeClaim(t, a.registry, record.Member)
	waitForPrivateHomeForwardTarget(t, b.manager, record.Member)

	a.manager.Stop()
	waitForBackupPeerState(t, b.manager, a.identity, false)
	sender := backupHomeKeys(t, 1)[0]
	message := &messaging.Message{
		MessageID: "offline-copy", Sender: hex.EncodeToString(sender.PubKey().Compressed()),
		Recipient: record.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}
	if _, err := b.store.Send(message, b.identity); err != nil {
		t.Fatal(err)
	}
	if sent := b.manager.ForwardMessage(message); sent != 0 {
		t.Fatalf("offline forward count = %d, want 0", sent)
	}
	if got, _ := b.store.List(record.Member, "inbox"); len(got) != 1 {
		t.Fatalf("home B messages = %d, want 1", len(got))
	}

	a.restartManager(t)
	connectBackupNode(t, a, serverB)
	waitForPrivateHomeMessage(t, a.store, record.Member)
	_, entries, err := a.store.AcknowledgeEntries(record.Member, []string{message.MessageID}, a.identity)
	if err != nil {
		t.Fatal(err)
	}
	a.manager.BroadcastHomeAck(record.Member, entries)
	waitForPrivateHomeAck(t, b.store, record.Member)

	if _, ok, _ := c.registry.Current(record.Member); ok {
		t.Fatal("third node stored the targeted open-mesh home record")
	}
	if got, _ := c.store.List(record.Member, "inbox"); len(got) != 0 {
		t.Fatalf("third node stored %d message copies", len(got))
	}
	frameMu.Lock()
	defer frameMu.Unlock()
	if len(thirdFrames) != 0 {
		t.Fatalf("third node received targeted frames: %v", thirdFrames)
	}
}

func TestBackupHomeOfflineAckAndRevocationCatchUp(t *testing.T) {
	t.Run("acknowledgement", func(t *testing.T) {
		keys := backupHomeKeys(t, 2)
		a := newBackupHomeMeshNode(t, keys[0], 0)
		b := newBackupHomeMeshNode(t, keys[1], 0)
		serverB := httptest.NewServer(b.manager.MeshHandler())
		t.Cleanup(serverB.Close)
		connectBackupNode(t, a, serverB)
		owner := backupHomeKeys(t, 1)[0]
		record := applyBackupClaim(t, b, owner, []string{a.identity, b.identity})
		waitForPrivateHomeClaim(t, a.registry, record.Member)
		a.manager.Stop()
		waitForBackupPeerState(t, b.manager, a.identity, false)

		copy := messaging.HomeMessageCopy{Message: messaging.Message{
			MessageID: "acked-offline", Sender: a.identity, Recipient: record.Member,
			MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
		}, AttestedBy: "local", EgressFloor: envelope.EgressPublicOK}
		if _, err := b.store.DeliverHomeMessageCopy(copy); err != nil {
			t.Fatal(err)
		}
		_, entries, err := b.store.AcknowledgeEntries(record.Member, []string{copy.MessageID}, b.identity)
		if err != nil {
			t.Fatal(err)
		}
		b.manager.BroadcastHomeAck(record.Member, entries)
		a.restartManager(t)
		connectBackupNode(t, a, serverB)
		waitForPrivateHomeClaim(t, a.registry, record.Member)
		rawCopy, _ := json.Marshal(copy)
		rawPayload, _ := json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{{Family: HomeCopyMessageBox, Data: rawCopy}}})
		if err := a.manager.onHomeCopy(b.identity, rawPayload); err != nil {
			t.Fatal(err)
		}
		waitForPrivateHomeAck(t, a.store, record.Member)
	})

	t.Run("revocation", func(t *testing.T) {
		keys := backupHomeKeys(t, 2)
		a := newBackupHomeMeshNode(t, keys[0], 0)
		b := newBackupHomeMeshNode(t, keys[1], 0)
		serverB := httptest.NewServer(b.manager.MeshHandler())
		t.Cleanup(serverB.Close)
		connectBackupNode(t, a, serverB)
		owner := backupHomeKeys(t, 1)[0]
		record := applyBackupClaim(t, b, owner, []string{a.identity, b.identity})
		waitForPrivateHomeClaim(t, a.registry, record.Member)
		a.manager.Stop()
		waitForBackupPeerState(t, b.manager, a.identity, false)
		before, changed, err := b.registry.RevokeMember(record.Member)
		if err != nil || !changed {
			t.Fatalf("revoke = %v, %v", changed, err)
		}
		b.manager.BroadcastHomeRevoke(record.Member, before)
		a.restartManager(t)
		connectBackupNode(t, a, serverB)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, ok, _ := a.registry.Current(record.Member); !ok {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("offline revocation did not catch up")
	})
}

func TestBackupHomeClosedMeshWithholdsPublicClass(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	closedID := hex.EncodeToString(keys[0].PubKey().Compressed())
	publicID := hex.EncodeToString(keys[1].PubKey().Compressed())
	closedStore, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	closedRegistry := messaging.NewPrivateHomeStore(closedStore, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowedHomes: []string{closedID, publicID},
		OwnIdentity: closedID,
	})
	manager := NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], AllowedPeers: []string{publicID},
		Classes: []PeerClass{{Name: "public", Peers: []string{publicID}, Exposure: "public"}},
	})
	manager.SetMsgStore(closedStore)
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: closedRegistry})
	t.Cleanup(func() {
		manager.Stop()
		_ = closedStore.Close()
	})
	public := newBackupHomeMeshNode(t, keys[1], 0)
	server := httptest.NewServer(manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, public, server)
	waitForBackupPeerState(t, manager, publicID, true)

	var frameMu sync.Mutex
	var frames []MessageType
	manager.applicationWriteHook = func(identity string, _ sendPath, payload []byte) {
		message, decodeErr := Decode(payload)
		if identity == publicID && decodeErr == nil && (message.Type == MsgHomeClaim || message.Type == MsgHomeCopy) {
			frameMu.Lock()
			frames = append(frames, message.Type)
			frameMu.Unlock()
		}
	}
	closed := &backupHomeMeshNode{key: keys[0], identity: closedID, store: closedStore, registry: closedRegistry, manager: manager}
	owner := backupHomeKeys(t, 1)[0]
	record := applyBackupClaim(t, closed, owner, []string{closedID, publicID})
	copy := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "closed-copy", Sender: closedID, Recipient: record.Member,
		MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}, AttestedBy: "local", EgressFloor: envelope.EgressMembersOnly}
	if _, err := closedStore.DeliverHomeMessageCopy(copy); err != nil {
		t.Fatal(err)
	}
	manager.ResyncPrivateHomes()

	if got := manager.RestrictedBackupHomes([]string{publicID}); len(got) != 1 || got[0] != publicID {
		t.Fatalf("restricted homes = %v", got)
	}
	target := peerSendTarget{identity: publicID}
	if sent := manager.sendPayloadToTargetsWithFloor([]byte("closed"), []peerSendTarget{target}, sendMessage, envelope.EgressMembersOnly); sent != 0 {
		t.Fatalf("closed-origin copy sent to public class: %d", sent)
	}
	if _, ok, _ := public.registry.Current(record.Member); ok {
		t.Fatal("public-class node stored the closed-mesh home record")
	}
	if got, _ := public.store.List(record.Member, "inbox"); len(got) != 0 {
		t.Fatalf("public-class node stored %d closed-origin copies", len(got))
	}
	frameMu.Lock()
	defer frameMu.Unlock()
	if len(frames) != 0 {
		t.Fatalf("public-class node received closed home frames: %v", frames)
	}
}

func TestBackupHomePeerDirectoryPrioritizesNamedHomeAtExchangeCap(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	selfID := hex.EncodeToString(keys[0].PubKey().Compressed())
	homeID := hex.EncodeToString(keys[1].PubKey().Compressed())
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	registry := messaging.NewPrivateHomeStore(store, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowAnyHome: true,
		OwnIdentity: selfID,
	})
	manager := NewManager(ManagerConfig{
		IdentityKey: keys[0], PeerExchange: true, MaxExchangePeers: 0,
	})
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry, TargetedHomes: true})
	owner := backupHomeKeys(t, 1)[0]
	homes := []string{selfID, homeID}
	sort.Strings(homes)
	record := signedGossipHomeRecord(t, owner, homes, time.Now().UnixMilli())
	if err := registry.Apply(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	manager.pex.mu.Lock()
	manager.pex.candidates[homeID] = &peerCandidate{
		Identity: homeID, URL: "wss://node.invalid/mesh", Floor: envelope.EgressPublicOK, AdvertisedAt: time.Now(),
	}
	manager.pex.mu.Unlock()
	selected := manager.exchangeCandidates(time.Now())
	if len(selected) != 1 || selected[0].Identity != homeID {
		t.Fatalf("selected home peers = %#v", selected)
	}
}
