package messaging

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/counters"
)

func deliveredNow() uint64 {
	return counters.Default.Operator().Families[counters.MessagesDelivered].Total
}

// A message counts once when it is newly stored for its recipient; a
// duplicate of a stored message and a refused one count nothing.
func TestMessagesCountWhenStoredNotWhenDuplicateOrRefused(t *testing.T) {
	s := testStore(t, Options{})
	sender, recipient, origin := testIdentity(t), testIdentity(t), testIdentity(t)

	before := deliveredNow()
	if _, err := s.Send(&Message{Sender: sender, Recipient: recipient, MessageBox: "box", Body: "one"}, origin); err != nil {
		t.Fatal(err)
	}
	if got := deliveredNow() - before; got != 1 {
		t.Fatalf("Send counted %d, want 1", got)
	}

	legacy := &Message{MessageID: "legacy-1", Sender: sender, Recipient: recipient, MessageBox: "box", Body: "two"}
	before = deliveredNow()
	if _, err := s.Deliver(legacy, "sender"); err != nil {
		t.Fatal(err)
	}
	if got := deliveredNow() - before; got != 1 {
		t.Fatalf("Deliver counted %d, want 1", got)
	}
	before = deliveredNow()
	if _, err := s.Deliver(legacy, "sender"); err != nil {
		t.Fatal(err)
	}
	if got := deliveredNow() - before; got != 0 {
		t.Fatalf("a duplicate counted %d, want 0", got)
	}

	before = deliveredNow()
	if _, err := s.Send(&Message{Sender: sender, Recipient: "", MessageBox: "box", Body: "x"}, origin); err == nil {
		t.Fatal("a message with no recipient was accepted")
	}
	if got := deliveredNow() - before; got != 0 {
		t.Fatalf("a refused message counted %d, want 0", got)
	}
}
