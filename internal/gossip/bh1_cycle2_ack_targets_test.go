package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

func TestBH1Cycle2AcknowledgementTargetsOnlySignedHomeHistory(t *testing.T) {
	keys := backupHomeKeys(t, 5)
	node := newBackupHomeMeshNode(t, keys[0], 0)
	owner, sender := keys[1], hex.EncodeToString(keys[2].PubKey().Compressed())
	oldHome := hex.EncodeToString(keys[3].PubKey().Compressed())
	newHome := hex.EncodeToString(keys[4].PubKey().Compressed())
	firstHomes := []string{node.identity, sender, oldHome}
	secondHomes := []string{node.identity, sender, newHome}
	sort.Strings(firstHomes)
	sort.Strings(secondHomes)
	first := signedGossipHomeRecord(t, owner, firstHomes, time.Now().UnixMilli())
	second := signedGossipHomeRecord(t, owner, secondHomes, first.IssuedAt+1)
	for _, record := range []messaging.PrivateHomeRecord{first, second} {
		if err := node.registry.Apply(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	_, hostileTarget, hostileFrames := newFloorWriterHarness(t, false)
	hostileHomes := []string{oldHome, hostileTarget.identity}
	for _, key := range backupHomeKeys(t, 24) {
		hostileHomes = append(hostileHomes, hex.EncodeToString(key.PubKey().Compressed()))
	}
	ids := make([]string, maxHomeAckIDs)
	for i := range ids {
		ids[i] = fmt.Sprintf("cycle2-ack-%04d", i)
		copy := messaging.HomeMessageCopy{Message: messaging.Message{
			MessageID: ids[i], Sender: sender, Recipient: first.Member,
			MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
		}, AttestedBy: sender, EgressFloor: envelope.EgressPublicOK}
		if _, err := node.store.DeliverHomeMessageCopy(copy); err != nil {
			t.Fatal(err)
		}
	}
	_, ids, err := node.store.AcknowledgeEntries(first.Member, ids, node.identity)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(HomeAckPayload{
		Recipient: first.Member, MessageIDs: ids, Homes: hostileHomes, EgressFloor: envelope.EgressPublicOK,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := node.manager.onHomeAck(sender, raw); err != nil {
		t.Fatal(err)
	}

	if got := protectedAckEntriesForTarget(t, node, oldHome); got != len(ids) {
		t.Fatalf("historical signed home entries = %d, want %d", got, len(ids))
	}
	if got := protectedAckEntriesForTarget(t, node, hostileTarget.identity); got != 0 {
		t.Fatalf("unsigned home gained %d protected acknowledgement entries", got)
	}
	if _, selected := node.manager.backupHomePeerSnapshot()[hostileTarget.identity]; selected {
		t.Fatal("unsigned home occupied a backup-home dial slot")
	}
	if err := node.manager.announcePrivateHomeAcks(hostileTarget, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-hostileFrames:
		t.Fatalf("unsigned home received acknowledgement frame %s", frame)
	default:
	}
}

func protectedAckEntriesForTarget(t *testing.T, node *backupHomeMeshNode, target string) int {
	t.Helper()
	count := 0
	err := node.store.ForEachProtectedAcknowledgementPage(target, maxHomeAckIDs, node.identity,
		func(_ string, entries []string, _ messaging.AcknowledgementRoute) error {
			count += len(entries)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return count
}
