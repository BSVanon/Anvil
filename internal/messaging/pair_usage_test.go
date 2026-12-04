package messaging

import (
	"path/filepath"
	"testing"
)

func TestPairUsageTracksSendAndAcknowledge(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "msgs"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	recipient := testIdentity(t)
	sender := "queue:0123456789abcdef0123456789abcdef"
	if m, b, err := store.PairUsage(sender, recipient); err != nil || m != 0 || b != 0 {
		t.Fatalf("empty usage = %d,%d,%v", m, b, err)
	}
	id, err := store.Send(&Message{Sender: sender, Recipient: recipient, MessageBox: "queue", Body: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if m, b, err := store.PairUsage(sender, recipient); err != nil || m != 1 || b != 5 {
		t.Fatalf("usage after send = %d,%d,%v", m, b, err)
	}
	if _, err := store.Acknowledge(recipient, []string{id}); err != nil {
		t.Fatal(err)
	}
	if m, b, err := store.PairUsage(sender, recipient); err != nil || m != 0 || b != 0 {
		t.Fatalf("usage after ack = %d,%d,%v", m, b, err)
	}
}
