package gossip

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/BSVanon/Anvil/internal/messaging"
)

func clientIDStore(t *testing.T) (*messaging.Store, *Manager) {
	t.Helper()
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	mgr := NewManager(ManagerConfig{Logger: slog.Default()})
	mgr.SetMsgStore(store)
	return store, mgr
}

// A client-chosen ID that looks like a derived one (64 lowercase hex, the form
// the stock client mints) must cross the mesh: the forward is marked
// ClientID so the receiver skips the derivation check.
func TestForwardKeepsClientChosenHexID(t *testing.T) {
	node, origin := newID(t)
	_, sender := newID(t)
	_, recipient := newID(t)
	sum := sha256.Sum256([]byte("client minted"))
	msg := &messaging.Message{
		MessageID: hex.EncodeToString(sum[:]), Sender: sender, Recipient: recipient,
		MessageBox: "box", Body: "hello", Timestamp: recentTimestamp(),
	}

	origin64 := NewManager(ManagerConfig{Logger: slog.Default(), IdentityKey: node})
	payload := origin64.signedForwardPayload(msg)
	if !payload.ClientID || payload.OriginNode != origin {
		t.Fatalf("a client-chosen ID must be marked: %+v", payload)
	}
	derived := &messaging.Message{Sender: sender, Recipient: recipient, MessageBox: "box", Body: "hello", Timestamp: recentTimestamp()}
	id, err := messaging.NewMessageID(derived, origin)
	if err != nil {
		t.Fatal(err)
	}
	derived.MessageID = id
	if origin64.signedForwardPayload(derived).ClientID {
		t.Fatal("an ID this node derived must not be marked as client-chosen")
	}

	store, mgr := clientIDStore(t)
	raw, _ := json.Marshal(payload)
	if err := mgr.onMsgForward("peer", raw); err != nil {
		t.Fatal(err)
	}
	got, err := store.List(recipient, "box")
	if err != nil || len(got) != 1 || got[0].MessageID != msg.MessageID {
		t.Fatalf("forwarded copy = %+v, %v", got, err)
	}

	// The same forward again is an idempotent drop, not a second copy.
	if err := mgr.onMsgForward("peer", raw); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.List(recipient, "box"); len(got) != 1 {
		t.Fatalf("duplicate forward stored %d copies", len(got))
	}

	// Unmarked, the same ID is still held to the derivation check.
	unmarked := payload
	unmarked.ClientID = false
	_, other := newID(t)
	unmarked.Message.Recipient = other
	d := messageForwardDigest(&unmarked.Message, origin)
	sig, _ := node.Sign(d[:])
	unmarked.Signature = hex.EncodeToString(sig.Serialize())
	raw, _ = json.Marshal(unmarked)
	_ = mgr.onMsgForward("peer", raw)
	if got, _ := store.List(other, "box"); len(got) != 0 {
		t.Fatalf("an unmarked derived-looking ID was accepted: %+v", got)
	}
}

// An ID is unique per recipient inbox: the same ID forwarded for two
// recipients delivers to both.
func TestForwardSameIDDifferentRecipients(t *testing.T) {
	node, _ := newID(t)
	_, sender := newID(t)
	_, r1 := newID(t)
	_, r2 := newID(t)
	store, mgr := clientIDStore(t)
	for _, recipient := range []string{r1, r2} {
		msg := &messaging.Message{MessageID: "shared-id", Sender: sender, Recipient: recipient, MessageBox: "box", Body: "b", Timestamp: recentTimestamp()}
		raw, _ := json.Marshal(originAttest(t, node, msg))
		if err := mgr.onMsgForward("peer", raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, recipient := range []string{r1, r2} {
		if got, _ := store.List(recipient, "box"); len(got) != 1 || got[0].MessageID != "shared-id" {
			t.Fatalf("recipient %s inbox = %+v", recipient[:8], got)
		}
	}
}
