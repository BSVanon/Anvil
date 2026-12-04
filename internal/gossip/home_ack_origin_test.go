package gossip

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
)

func TestHomeAckTranslatesSenderHomeOrigin(t *testing.T) {
	receiver, registry, receiverStore, keys := privateHomeManager(t)
	hexKey := func(name string) string { return hex.EncodeToString(keys[name].PubKey().Compressed()) }
	homes := []string{hexKey("self"), hexKey("allowed")}
	sort.Strings(homes)
	claim := signedGossipHomeRecord(t, keys["member"], homes, time.Now().UnixMilli())
	if err := registry.Apply(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	receiver.SetMessagingPolicy(MessagingPolicy{
		PrivateHomes: registry,
		Home:         messaging.NewPrivateHomeResolver(registry, hexKey("self"), messaging.AlwaysUnadvertised),
	})

	senderStore, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = senderStore.Close() })
	senderHome := NewManager(ManagerConfig{IdentityKey: keys["allowed"], AllowedPeers: []string{hexKey("self")}})
	first := &messaging.Message{
		MessageID: "shared-home-origin", Sender: hexKey("sender"), Recipient: claim.Member,
		MessageBox: "inbox", Body: "first",
	}
	if _, err := senderStore.Send(first, hexKey("allowed")); err != nil {
		t.Fatal(err)
	}
	forwardToHome(t, receiver, senderHome, hexKey("allowed"), first)

	_, entries, err := senderStore.AcknowledgeEntries(claim.Member, []string{first.MessageID}, hexKey("allowed"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(HomeAckPayload{Recipient: claim.Member, MessageIDs: entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.onHomeAck(hexKey("allowed"), raw); err != nil {
		t.Fatal(err)
	}
	if held, err := receiverStore.List(claim.Member, "inbox"); err != nil || len(held) != 0 {
		t.Fatalf("acknowledged copy at other home = %+v, %v", held, err)
	}

	fresh := &messaging.Message{
		MessageID: first.MessageID, Sender: first.Sender, Recipient: first.Recipient,
		MessageBox: first.MessageBox, Body: "fresh", Timestamp: first.Timestamp + 5,
	}
	if _, err := senderStore.Send(fresh, hexKey("allowed")); err != nil {
		t.Fatal(err)
	}
	forwardToHome(t, receiver, senderHome, hexKey("allowed"), fresh)
	if held, err := receiverStore.List(claim.Member, "inbox"); err != nil || len(held) != 1 || held[0].Body != "fresh" {
		t.Fatalf("fresh copy at other home = %+v, %v", held, err)
	}
}

func forwardToHome(t *testing.T, receiver, sender *Manager, senderIdentity string, message *messaging.Message) {
	t.Helper()
	raw, err := json.Marshal(sender.signedForwardPayload(message))
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.onMsgForward(senderIdentity, raw); err != nil {
		t.Fatal(err)
	}
}
