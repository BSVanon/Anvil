package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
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

func TestBH1Cycle2RelayedMessageCopyKeepsClosedFloor(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	identities := make([]string, len(keys))
	for i, key := range keys {
		identities[i] = hex.EncodeToString(key.PubKey().Compressed())
	}
	homes := append([]string(nil), identities...)
	sort.Strings(homes)

	b := newBackupHomeMeshNode(t, keys[1], 0)
	c := newBackupHomeMeshNode(t, keys[2], 0)
	storeA, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeA.Close() })
	registryA := messaging.NewPrivateHomeStore(storeA, messaging.PrivateHomeOptions{
		MaxMembers: 20, MaxTTL: 3600, AllowedHomes: homes, OwnIdentity: identities[0],
	})
	a := &backupHomeMeshNode{key: keys[0], identity: identities[0], store: storeA, registry: registryA}
	a.manager = NewManager(ManagerConfig{
		Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0], AllowedPeers: []string{b.identity},
	})
	copyTTL := int64(60)
	a.manager.SetMsgStore(storeA)
	a.manager.SetMessagingPolicy(MessagingPolicy{
		PrivateHomes: registryA, TargetedHomes: true, ForwardCopyTTLSeconds: &copyTTL,
		Home: messaging.NewPrivateHomeResolver(registryA, a.identity, messaging.AlwaysUnadvertised),
	})
	t.Cleanup(a.manager.Stop)

	serverB := httptest.NewServer(b.manager.MeshHandler())
	t.Cleanup(serverB.Close)
	connectBackupNode(t, a, serverB)
	connectBackupNode(t, c, serverB)
	waitForBackupPeerState(t, b.manager, a.identity, true)
	waitForBackupPeerState(t, b.manager, c.identity, true)

	owner := backupHomeKeys(t, 1)[0]
	record := signedGossipHomeRecord(t, owner, homes, time.Now().UnixMilli())
	for _, registry := range []*messaging.PrivateHomeStore{a.registry, b.registry, c.registry} {
		if err := registry.Apply(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	a.manager.ResyncPrivateHomes()
	b.manager.ResyncPrivateHomes()
	c.manager.ResyncPrivateHomes()
	waitForCycle2ForwardTarget(t, a.manager, record.Member, b.identity)
	waitForCycle2ForwardTarget(t, b.manager, record.Member, c.identity)

	var framesAtC atomic.Int32
	b.manager.applicationWriteHook = func(identity string, path sendPath, payload []byte) {
		if identity != c.identity || path != sendMessage {
			return
		}
		frame, decodeErr := Decode(payload)
		if decodeErr == nil && frame.Type == MsgForward {
			framesAtC.Add(1)
		}
	}

	ingress, _ := ec.NewPrivateKey()
	sender, _ := ec.NewPrivateKey()
	message := &messaging.Message{
		MessageID: "cycle2-closed-floor", Sender: hex.EncodeToString(sender.PubKey().Compressed()),
		Recipient: record.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}
	forward := originAttest(t, ingress, message)
	raw, err := json.Marshal(forward)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.manager.onMsgForward(hex.EncodeToString(ingress.PubKey().Compressed()), raw); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(750 * time.Millisecond)
	for time.Now().Before(deadline) {
		stored, listErr := c.store.List(record.Member, "inbox")
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(stored) != 0 || framesAtC.Load() != 0 {
			t.Fatalf("public home received closed-origin message: frames=%d stored=%d", framesAtC.Load(), len(stored))
		}
		time.Sleep(20 * time.Millisecond)
	}
	storedA, err := a.store.List(record.Member, "inbox")
	if err != nil || len(storedA) != 1 || storedA[0].EgressFloor != envelope.EgressMembersOnly {
		t.Fatalf("closed home stored message = %+v, err=%v", storedA, err)
	}
}

func waitForCycle2ForwardTarget(t *testing.T, manager *Manager, recipient, identity string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, target := range manager.selectedForwardPeers(recipient, "") {
			if target.identity == identity {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("home %s did not acknowledge owner %s", truncate(identity), truncate(recipient))
}
