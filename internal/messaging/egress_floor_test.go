package messaging

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func TestMessageEgressFloorPersistsAndOldRecordsFailClosed(t *testing.T) {
	path := t.TempDir()
	store, err := NewStore(path, Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	sender, _ := ec.NewPrivateKey()
	recipient, _ := ec.NewPrivateKey()
	senderID := fmt.Sprintf("%x", sender.PubKey().Compressed())
	recipientID := fmt.Sprintf("%x", recipient.PubKey().Compressed())
	protected := &Message{
		MessageID: "protected", Sender: senderID, Recipient: recipientID,
		MessageBox: "box", Body: "protected", Timestamp: 1,
	}
	if inserted, err := store.Deliver(protected, senderID, envelope.EgressMembersOnly); err != nil || !inserted {
		t.Fatalf("Deliver protected = %t, %v", inserted, err)
	}
	local := &Message{Sender: senderID, Recipient: recipientID, MessageBox: "box", Body: "local", Timestamp: 2}
	if _, err := store.Send(local, senderID); err != nil {
		t.Fatal(err)
	}
	legacy := &StoredMessage{
		Message:    Message{MessageID: "legacy", Sender: senderID, Recipient: recipientID, MessageBox: "box", Body: "legacy", Timestamp: 3},
		AttestedBy: "unknown",
	}
	if inserted, err := store.insertAndNotify(legacy); err != nil || !inserted {
		t.Fatalf("insert legacy = %t, %v", inserted, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewStore(path, Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	messages, err := store.List(recipientID, "box")
	if err != nil {
		t.Fatal(err)
	}
	floors := make(map[string]envelope.EgressFloor, len(messages))
	for _, message := range messages {
		floors[message.Body] = message.EgressFloor
		raw, err := json.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "egress") || strings.Contains(string(raw), "receivedAt") {
			t.Fatalf("storage metadata escaped list JSON: %s", raw)
		}
	}
	if floors["protected"] != envelope.EgressMembersOnly {
		t.Fatalf("protected floor after restart = %d", floors["protected"])
	}
	if floors["local"] != envelope.EgressPublicOK {
		t.Fatalf("local API floor after restart = %d", floors["local"])
	}
	if floors["legacy"] != envelope.EgressMembersOnly {
		t.Fatalf("fieldless legacy floor = %d, want members_only", floors["legacy"])
	}
}

func TestDeliverCopyStoresIngressFloorOutsideWireMessage(t *testing.T) {
	store, err := NewStore(t.TempDir(), Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sender, recipient := testIdentity(t), testIdentity(t)
	message := &Message{MessageID: "copy", Sender: sender, Recipient: recipient, MessageBox: "box", Body: "body", Timestamp: 1}
	if inserted, err := store.DeliverCopy(message, sender, 60, envelope.EgressMembersOnly); err != nil || !inserted {
		t.Fatalf("DeliverCopy = %t, %v", inserted, err)
	}
	stored, err := store.List(recipient, "box")
	if err != nil || len(stored) != 1 || stored[0].EgressFloor != envelope.EgressMembersOnly {
		t.Fatalf("stored copy = %+v, %v", stored, err)
	}
	raw, _ := json.Marshal(message)
	if strings.Contains(string(raw), "egress") {
		t.Fatalf("wire Message contains storage floor: %s", raw)
	}
}
