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
)

func TestBH1Cycle3OwnerRouteHistoryIsBoundedAndKeepsAckTarget(t *testing.T) {
	keys := backupHomeKeys(t, 30)
	hub := newBackupHomeMeshNode(t, keys[0], 100)
	source := newBackupHomeMeshNode(t, keys[1], 100)
	relay := newBackupHomeMeshNode(t, keys[2], 100)
	server := httptest.NewServer(hub.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, source, server)
	connectBackupNode(t, relay, server)
	waitForMesh(t, 5*time.Second, func() bool { return relay.manager.ForwardTargetCount("unknown") == 1 })

	owner := keys[3]
	oldHome := hex.EncodeToString(keys[4].PubKey().Compressed())
	first := applyBackupClaim(t, source, owner, []string{hub.identity, source.identity, oldHome})
	waitForPrivateHomeClaim(t, hub.registry, first.Member)
	message := &messaging.Message{
		MessageID: "cycle3-route-acked", Sender: hex.EncodeToString(keys[5].PubKey().Compressed()),
		Recipient: first.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}
	if sent := relay.manager.ForwardMessage(message); sent != 1 {
		t.Fatalf("message sent to %d peers, want hub", sent)
	}
	waitForCycle3StoredMessages(t, hub.store, first.Member, 1)
	_, entries, err := hub.store.AcknowledgeEntries(first.Member, []string{message.MessageID}, hub.identity)
	if err != nil {
		t.Fatal(err)
	}
	hub.manager.BroadcastHomeAck(first.Member, entries)

	for i, freshKey := range keys[6:30] {
		homes := []string{hub.identity, source.identity, hex.EncodeToString(freshKey.PubKey().Compressed())}
		sort.Strings(homes)
		record := signedGossipHomeRecord(t, owner, homes, first.IssuedAt+int64(i)+1)
		if err := source.registry.Apply(context.Background(), record); err != nil {
			t.Fatal(err)
		}
		source.manager.BroadcastHomeRecord(record)
		waitForCycle3RecordVersion(t, hub.registry, record.Member, record.IssuedAt)
	}

	route, err := hub.registry.RoutingHomesWithFloor(first.Member)
	if err != nil {
		t.Fatal(err)
	}
	if len(route.Homes) > 12 {
		t.Fatalf("stored route homes = %d, want at most 12", len(route.Homes))
	}
	if len(route.History) > 4 {
		t.Fatalf("stored route versions = %d, want at most 4", len(route.History))
	}
	if !containsHome(route.Homes, oldHome) {
		t.Fatal("acknowledgement-protected old home was dropped from owner route")
	}
	historyKeptOldHome := false
	for _, version := range route.History {
		historyKeptOldHome = historyKeptOldHome || containsHome(version.Homes, oldHome)
	}
	if !historyKeptOldHome {
		t.Fatal("acknowledgement-protected old home was dropped from bounded history")
	}
	ackRoutes := 0
	err = hub.store.ForEachProtectedAcknowledgementPage(oldHome, 10, hub.identity,
		func(recipient string, protectedEntries []string, protected messaging.AcknowledgementRoute) error {
			if recipient == first.Member && len(protectedEntries) > 0 {
				ackRoutes++
				if len(protected.Homes) > 12 || !containsHome(protected.Homes, oldHome) {
					t.Fatalf("protected acknowledgement targets = %v", protected.Homes)
				}
				if protected.EgressFloor != envelope.EgressPublicOK {
					t.Fatalf("protected acknowledgement floor = %v", protected.EgressFloor)
				}
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if ackRoutes != 1 {
		t.Fatalf("protected acknowledgement routes = %d, want one", ackRoutes)
	}
}

func waitForCycle3RecordVersion(t *testing.T, registry *messaging.PrivateHomeStore, member string, issuedAt int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		record, ok, err := registry.Current(member)
		if err != nil {
			t.Fatal(err)
		}
		if ok && record.IssuedAt == issuedAt {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	record, ok, err := registry.Current(member)
	t.Fatalf("record version = %d/%t/%v, want %d", record.IssuedAt, ok, err, issuedAt)
}
