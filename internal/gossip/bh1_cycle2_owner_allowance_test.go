package gossip

import (
	"encoding/hex"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func TestBH1Cycle2OpenMeshNewOwnerAllowanceAndStoredUpdate(t *testing.T) {
	node, sender := newCycle2OwnerAllowanceNode(t, true)
	records, owners := cycle2OwnerRecords(t, node.identity, sender, 25, time.Now().UnixMilli())
	sendCycle2OwnerRecords(t, node, sender, records)
	if got := node.registry.Count(); got != 20 {
		t.Fatalf("open-mesh owners = %d, want default allowance 20", got)
	}
	if _, ok, err := node.registry.Current(records[20].Member); err != nil || ok {
		t.Fatalf("owner beyond allowance present=%t err=%v", ok, err)
	}
	updated := signedGossipHomeRecord(t, owners[0], records[0].Homes, records[0].IssuedAt+100)
	sendCycle2OwnerRecords(t, node, sender, []messaging.PrivateHomeRecord{updated})
	current, ok, err := node.registry.Current(updated.Member)
	if err != nil || !ok || current.IssuedAt != updated.IssuedAt {
		t.Fatalf("stored owner update = %+v present=%t err=%v", current, ok, err)
	}
}

func TestBH1Cycle2ClosedMeshDoesNotApplyNewOwnerAllowance(t *testing.T) {
	node, sender := newCycle2OwnerAllowanceNode(t, false)
	records, _ := cycle2OwnerRecords(t, node.identity, sender, 25, time.Now().UnixMilli())
	sendCycle2OwnerRecords(t, node, sender, records)
	if got := node.registry.Count(); got != len(records) {
		t.Fatalf("closed-mesh owners = %d, want %d", got, len(records))
	}
}

func TestBH1Cycle2NewOwnerAllowanceIsNodeWideAcrossPeers(t *testing.T) {
	node, firstSender := newCycle2OwnerAllowanceNode(t, true)
	node.manager.SetMessagingPolicy(MessagingPolicy{
		PrivateHomes: node.registry, TargetedHomes: true, BackupHomeNewOwnersPerHour: 2,
	})
	firstRecords, _ := cycle2OwnerRecords(t, node.identity, firstSender, 2, time.Now().UnixMilli())
	sendCycle2OwnerRecords(t, node, firstSender, firstRecords)
	secondSenderKey := backupHomeKeys(t, 1)[0]
	secondSender := hex.EncodeToString(secondSenderKey.PubKey().Compressed())
	secondRecords, _ := cycle2OwnerRecords(t, node.identity, secondSender, 1, time.Now().UnixMilli()+100)
	sendCycle2OwnerRecords(t, node, secondSender, secondRecords)
	if got := node.registry.Count(); got != 2 {
		t.Fatalf("node-wide allowance stored %d owners, want 2", got)
	}
	if _, ok, err := node.registry.Current(secondRecords[0].Member); err != nil || ok {
		t.Fatalf("second peer bypassed node-wide allowance: present=%t err=%v", ok, err)
	}
}

func newCycle2OwnerAllowanceNode(t *testing.T, open bool) (*backupHomeMeshNode, string) {
	t.Helper()
	keys := backupHomeKeys(t, 2)
	nodeID := hex.EncodeToString(keys[0].PubKey().Compressed())
	sender := hex.EncodeToString(keys[1].PubKey().Compressed())
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	options := messaging.PrivateHomeOptions{MaxMembers: 64, MaxTTL: 3600, OwnIdentity: nodeID}
	managerConfig := ManagerConfig{Wallet: wallet.NewTestWallet(t, keys[0]), IdentityKey: keys[0]}
	if open {
		options.AllowAnyHome = true
	} else {
		options.AllowedHomes = []string{nodeID, sender}
		managerConfig.AllowedPeers = []string{sender}
	}
	registry := messaging.NewPrivateHomeStore(store, options)
	manager := NewManager(managerConfig)
	manager.SetMsgStore(store)
	manager.SetMessagingPolicy(MessagingPolicy{PrivateHomes: registry, TargetedHomes: open})
	node := &backupHomeMeshNode{key: keys[0], identity: nodeID, store: store, registry: registry, manager: manager}
	t.Cleanup(func() {
		manager.Stop()
		_ = store.Close()
	})
	return node, sender
}

func cycle2OwnerRecords(t *testing.T, nodeID, sender string, count int, issuedAt int64) ([]messaging.PrivateHomeRecord, []*ec.PrivateKey) {
	t.Helper()
	homes := []string{nodeID, sender}
	sort.Strings(homes)
	owners := backupHomeKeys(t, count)
	records := make([]messaging.PrivateHomeRecord, count)
	for i := range owners {
		records[i] = signedGossipHomeRecord(t, owners[i], homes, issuedAt+int64(i))
	}
	return records, owners
}

func sendCycle2OwnerRecords(t *testing.T, node *backupHomeMeshNode, sender string, records []messaging.PrivateHomeRecord) {
	t.Helper()
	raw, err := json.Marshal(HomeClaimPayload{Records: records})
	if err != nil {
		t.Fatal(err)
	}
	if err := node.manager.onHomeClaim(sender, raw); err != nil {
		t.Fatal(err)
	}
}
