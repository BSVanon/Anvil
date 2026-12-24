package gossip

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/BSVanon/Anvil/internal/messaging"
)

func forwardRaw(t *testing.T, payload any) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A mesh peer that re-signs a legitimate v2 ID as its own origin, with other
// content and clientId=true, must not suppress or remove the legitimate
// message, in either arrival order: the inbox slot includes the origin node.
func TestForwardedV2IDCannotBeSquatted(t *testing.T) {
	for _, attackerFirst := range []bool{true, false} {
		msg, legit, _ := v2Forward(t)
		attacker, attackerHex := newID(t)
		forged := legit
		forged.Message.Body = "ATTACKER CONTENT"
		forged.OriginNode = attackerHex
		forged.ClientID = true
		d := messageForwardDigest(&forged.Message, attackerHex)
		sig, _ := attacker.Sign(d[:])
		forged.Signature = hex.EncodeToString(sig.Serialize())

		store, mgr := clientIDStore(t)
		order := [][]byte{forwardRaw(t, legit), forwardRaw(t, forged)}
		if attackerFirst {
			order[0], order[1] = order[1], order[0]
		}
		for _, raw := range order {
			_ = mgr.onMsgForward("peer", raw)
		}
		got, _ := store.List(msg.Recipient, msg.MessageBox)
		found := false
		for _, g := range got {
			if g.Body == "body" {
				found = true
			}
		}
		if !found {
			t.Fatalf("attackerFirst=%v: the legitimate message is missing from %+v", attackerFirst, got)
		}
	}
}

// A forward with the slot of an acknowledged message and a newer signed
// timestamp is a fresh send and is stored; a replay of the acknowledged one
// (same timestamp, even through a node that never saw it) is dropped.
func TestForwardAfterAcknowledgeNeedsNewTimestamp(t *testing.T) {
	node, _ := newID(t)
	_, sender := newID(t)
	_, recipient := newID(t)
	sum := sha256.Sum256([]byte("same text again"))
	id := hex.EncodeToString(sum[:])
	origin := NewManager(ManagerConfig{Logger: slog.Default(), IdentityKey: node})
	signed := func(ts int64) []byte {
		m := &messaging.Message{MessageID: id, Sender: sender, Recipient: recipient, MessageBox: "box", Body: "hi", Timestamp: ts}
		return forwardRaw(t, origin.signedForwardPayload(m))
	}

	store, mgr := clientIDStore(t)
	first := signed(recentTimestamp())
	if err := mgr.onMsgForward("peer", first); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.List(recipient, "box"); len(got) != 1 {
		t.Fatalf("first forward stored %d", len(got))
	}
	if _, err := store.Acknowledge(recipient, []string{id}); err != nil {
		t.Fatal(err)
	}

	// Replay through a fresh dedup table: the tombstone alone must refuse it.
	replayMgr := NewManager(ManagerConfig{Logger: slog.Default()})
	replayMgr.SetMsgStore(store)
	_ = replayMgr.onMsgForward("peer", first)
	if got, _ := store.List(recipient, "box"); len(got) != 0 {
		t.Fatalf("a replay of an acknowledged message was stored: %+v", got)
	}

	if err := mgr.onMsgForward("peer", signed(recentTimestamp()+100)); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.List(recipient, "box"); len(got) != 1 {
		t.Fatalf("a fresh send after the acknowledge stored %d, want 1", len(got))
	}
}
