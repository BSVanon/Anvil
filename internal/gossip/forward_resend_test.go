package gossip

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/messaging"
)

// recentTimestamp is a signed timestamp inside every store's ttl_seconds: a
// forward signed longer ago than ttl_seconds is dropped as a possible replay.
func recentTimestamp() int64 { return time.Now().Unix() }

// A middle node that holds a relay copy of a message must store and relay a
// newer send of the same slot (a resend after the recipient acknowledged the
// first at its home), not drop it because the slot is taken. An echo of the
// held send is still neither stored again nor relayed.
func TestRelayNodeRelaysResendWhileHoldingOldCopy(t *testing.T) {
	store := newForwardTestStore(t)
	mgr := NewManager(ManagerConfig{Logger: slog.Default()})
	mgr.SetMsgStore(store)
	mgr.SetMessagingPolicy(MessagingPolicy{
		ForwardCopyTTLSeconds: ttlPtr(86400),
		Home:                  stubHomeResolver{state: messaging.Elsewhere},
	})
	relays := observeForwardRelays(t, mgr)
	origin, _ := newID(t)
	_, sender := newID(t)
	_, recipient := newID(t)
	now := time.Now().Unix()
	signed := func(body string, ts int64) []byte {
		msg := &messaging.Message{
			MessageID: "resent", Sender: sender, Recipient: recipient,
			MessageBox: "box", Body: body, Timestamp: ts,
		}
		raw, err := json.Marshal(originAttest(t, origin, msg))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	first := signed("first ciphertext", now-10)
	for _, raw := range [][]byte{first, signed("second ciphertext", now)} {
		if err := mgr.onMsgForward("peer", raw); err != nil {
			t.Fatal(err)
		}
	}
	if *relays != 2 {
		t.Fatalf("relays = %d, want 2 (the first send and the resend)", *relays)
	}
	held, _ := store.List(recipient, "box")
	if len(held) != 1 || held[0].Body != "second ciphertext" {
		t.Fatalf("middle node holds %+v, want only the resend", held)
	}
	// The first send again, through a dedup table that never saw it: older
	// than the held copy, so it changes nothing.
	replay := NewManager(ManagerConfig{Logger: slog.Default()})
	replay.SetMsgStore(store)
	replay.SetMessagingPolicy(MessagingPolicy{
		ForwardCopyTTLSeconds: ttlPtr(86400),
		Home:                  stubHomeResolver{state: messaging.Elsewhere},
	})
	replayRelays := observeForwardRelays(t, replay)
	if err := replay.onMsgForward("peer", first); err != nil {
		t.Fatal(err)
	}
	if held, _ = store.List(recipient, "box"); *replayRelays != 0 || len(held) != 1 || held[0].Body != "second ciphertext" {
		t.Fatalf("an older copy changed the relay: relays=%d held=%+v", *replayRelays, held)
	}
}

// A signed forward replayed after the acknowledgement must not deliver the
// acknowledged message again. The tombstone and the freshness window are both
// max(ttl_seconds, 3600) seconds, so here, with ttl_seconds = 2, the replay
// three seconds later is refused by the live tombstone; the age drop itself
// (a replay older than the window, whose tombstone has expired) is pinned by
// TestForwardWindowIsAnHourUnderASmallTTL and the messaging window test.
func TestForwardReplayWithinTheWindowIsRefusedByTheTombstone(t *testing.T) {
	store, err := messaging.NewStore(t.TempDir(), messaging.Options{TTLSeconds: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	newMgr := func() *Manager {
		m := NewManager(ManagerConfig{Logger: slog.Default()})
		m.SetMsgStore(store)
		return m
	}
	origin, _ := newID(t)
	_, sender := newID(t)
	_, recipient := newID(t)
	msg := &messaging.Message{
		MessageID: "replayed", Sender: sender, Recipient: recipient,
		MessageBox: "box", Body: "once", Timestamp: time.Now().Unix(),
	}
	raw, err := json.Marshal(originAttest(t, origin, msg))
	if err != nil {
		t.Fatal(err)
	}
	if err := newMgr().onMsgForward("peer", raw); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Acknowledge(recipient, []string{"replayed"}); err != nil || n != 1 {
		t.Fatalf("Acknowledge = %d, %v", n, err)
	}
	time.Sleep(3100 * time.Millisecond) // past ttl_seconds, inside the window: the tombstone is still live
	if err := newMgr().onMsgForward("peer", raw); err != nil {
		t.Fatal(err)
	}
	if held, _ := store.List(recipient, "box"); len(held) != 0 {
		t.Fatalf("a replay past ttl_seconds, inside the window, delivered %+v again", held)
	}
	// A fresh copy, signed after the acknowledgement, is still delivered.
	fresh := *msg
	fresh.Body, fresh.Timestamp = "fresh", time.Now().Unix()
	raw, err = json.Marshal(originAttest(t, origin, &fresh))
	if err != nil {
		t.Fatal(err)
	}
	if err := newMgr().onMsgForward("peer", raw); err != nil {
		t.Fatal(err)
	}
	if held, _ := store.List(recipient, "box"); len(held) != 1 || held[0].Body != "fresh" {
		t.Fatalf("a fresh copy = %+v, want delivered", held)
	}
}
