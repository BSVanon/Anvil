package messaging

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/envelope"
)

// A message that came through a closed mesh or a private peer class (a floor
// that is not public) must not count into the public messages_delivered total:
// a node that later opens would otherwise publish that traffic's size.
func TestDeliveredCountSplitsByEgressFloor(t *testing.T) {
	store, err := NewStore(t.TempDir(), Options{TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sender, recipient := testIdentity(t), testIdentity(t)
	deliver := func(id string, floors ...envelope.EgressFloor) {
		t.Helper()
		message := &Message{MessageID: id, Sender: sender, Recipient: recipient, MessageBox: "inbox", Body: "ciphertext", Timestamp: 1}
		if inserted, err := store.Deliver(message, sender, floors...); err != nil || !inserted {
			t.Fatalf("deliver %s = %v, %v", id, inserted, err)
		}
	}
	total := func(name string) uint64 { return counters.Default.Operator().Families[name].Total }
	public, private := total("messages_delivered"), total("messages_delivered_private")

	deliver("open-1")
	deliver("open-2", envelope.EgressPublicOK)
	if got := total("messages_delivered") - public; got != 2 {
		t.Fatalf("public count grew by %d for two open messages, want 2", got)
	}
	deliver("closed-1", envelope.EgressMembersOnly)
	copyIn := HomeMessageCopy{
		Message:     Message{MessageID: "closed-copy", Sender: sender, Recipient: recipient, MessageBox: "inbox", Body: "ciphertext", Timestamp: 1},
		AttestedBy:  sender,
		EgressFloor: envelope.EgressMembersOnly,
	}
	if inserted, err := store.DeliverHomeMessageCopy(copyIn); err != nil || !inserted {
		t.Fatalf("home copy = %v, %v", inserted, err)
	}
	if got := total("messages_delivered") - public; got != 2 {
		t.Fatalf("public count = +%d after closed-origin messages, want +2", got)
	}
	if got := total("messages_delivered_private") - private; got != 2 {
		t.Fatalf("operator-only count = +%d, want +2", got)
	}
}
