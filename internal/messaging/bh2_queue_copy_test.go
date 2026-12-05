package messaging

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

func TestHomeQueueCopyDeduplicatesStableID(t *testing.T) {
	store, err := NewStore(t.TempDir(), Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	recipient := privateHomeKeyHex(privateHomeKey(t))
	copy := HomeMessageCopy{Message: Message{
		MessageID: "same-queue-copy", Sender: "queue:00112233445566778899aabbccddeeff",
		Recipient: recipient, MessageBox: "queue", Body: "opaque", Timestamp: time.Now().Unix(),
	}, AttestedBy: privateHomeKeyHex(privateHomeKey(t)), EgressFloor: envelope.EgressPublicOK}
	if stored, err := store.DeliverHomeQueueCopy(copy); err != nil || !stored {
		t.Fatalf("first copy stored=%t err=%v", stored, err)
	}
	if stored, err := store.DeliverHomeQueueCopy(copy); err != nil || stored {
		t.Fatalf("duplicate copy stored=%t err=%v", stored, err)
	}
	messages, err := store.List(recipient, "queue")
	if err != nil || len(messages) != 1 || messages[0].MessageID != copy.MessageID {
		t.Fatalf("messages=%+v err=%v", messages, err)
	}
}
