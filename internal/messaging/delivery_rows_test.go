package messaging

import (
	"strconv"
	"testing"
	"time"
)

// A home older than copy-aware acknowledgements replays its bare tombstones on
// every reconnect. Once one has been applied here, a replay of the same bare
// ID must not delete a fresh resend that arrived after it.
func TestBareAcknowledgementReplayKeepsFreshResend(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 3600})
	alice, r, origin := testIdentity(t), testIdentity(t), testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	if ok, err := s.Deliver(slotMsg(alice, r, "X", "first", now.Unix()-10), origin); !ok || err != nil {
		t.Fatalf("first copy = %v, %v", ok, err)
	}
	if n, err := s.ApplyAcknowledgementEntries(r, []string{"X"}, ""); err != nil || n != 1 {
		t.Fatalf("live bare acknowledgement = %d, %v", n, err)
	}
	now = now.Add(5 * time.Second)
	if ok, err := s.Deliver(slotMsg(alice, r, "X", "fresh", now.Unix()), origin); !ok || err != nil {
		t.Fatalf("fresh resend = %v, %v", ok, err)
	}
	now = now.Add(time.Minute)
	if n, err := s.ApplyAcknowledgementEntries(r, []string{"X"}, ""); err != nil || n != 0 {
		t.Fatalf("replayed bare acknowledgement deleted %d, %v; want 0", n, err)
	}
	if got, _ := s.List(r, "b"); len(got) != 1 || got[0].Body != "fresh" {
		t.Fatalf("held = %+v, want the fresh resend", got)
	}
	// A bare ID this home never applied still deletes what it holds.
	other := testIdentity(t)
	if ok, _ := s.Deliver(slotMsg(alice, other, "Y", "held", now.Unix()), origin); !ok {
		t.Fatal("not stored")
	}
	if n, err := s.ApplyAcknowledgementEntries(other, []string{"Y"}, ""); err != nil || n != 1 {
		t.Fatalf("first bare acknowledgement of Y = %d, %v", n, err)
	}
}

// A tombstone written before acknowledgement IDs were checked (any non-blank
// string) must not reach a co-home as an entry it refuses: a home drops a
// whole page that holds one malformed entry.
func TestAcknowledgementPageSkipsMalformedLegacyTombstones(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 3600})
	r := testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	s.writeMu.Lock()
	for _, legacy := range []string{"has space", "a\x00b\x00c", "bad\x00nonnumeric"} {
		if err := s.putAckTombstoneLocked(r, legacy, now.Unix()); err != nil {
			s.writeMu.Unlock()
			t.Fatal(err)
		}
	}
	s.writeMu.Unlock()
	if _, err := s.Acknowledge(r, []string{"good"}); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := s.ForEachAcknowledgementPage(r, 100, "", func(entries []string) error {
		got = append(got, entries...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "good\x00"+strconv.FormatInt(now.Unix(), 10) {
		t.Fatalf("replayed entries = %q, want only the valid one", got)
	}
	for _, entry := range got {
		if !ValidAckEntry(entry) {
			t.Fatalf("replayed malformed entry %q", entry)
		}
	}
}

// A relay copy is superseded by a newer send of the same slot: a middle node
// that holds the old copy stores and relays the fresh one instead of dropping
// it. A copy that is not newer (a replay, or an echo of the same send) changes
// nothing.
func TestDeliverCopyReplacesHeldCopyWithNewerSend(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 3600})
	alice, r, origin := testIdentity(t), testIdentity(t), testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	if ok, err := s.DeliverCopy(slotMsg(alice, r, "X", "old", now.Unix()), origin, 600); !ok || err != nil {
		t.Fatalf("first copy = %v, %v", ok, err)
	}
	if ok, _ := s.DeliverCopy(slotMsg(alice, r, "X", "old", now.Unix()), origin, 600); ok {
		t.Fatal("an echo of the held copy was stored again")
	}
	if ok, _ := s.DeliverCopy(slotMsg(alice, r, "X", "older", now.Unix()-5), origin, 600); ok {
		t.Fatal("an older copy replaced the held one")
	}
	now = now.Add(5 * time.Second)
	if ok, err := s.DeliverCopy(slotMsg(alice, r, "X", "fresh", now.Unix()), origin, 600); !ok || err != nil {
		t.Fatalf("newer send = %v, %v; want stored", ok, err)
	}
	got, _ := s.List(r, "b")
	if len(got) != 1 || got[0].Body != "fresh" || got[0].Timestamp != now.Unix() {
		t.Fatalf("held = %+v, want only the newer send", got)
	}
	node, err := readCounter(s.db, keyNodeCounter)
	if err != nil || node.Count != 1 || node.Bytes != int64(len("fresh")) {
		t.Fatalf("node counter = %+v, %v", node, err)
	}
	// Another origin's copy of the ID keeps its own slot.
	if ok, _ := s.DeliverCopy(slotMsg(alice, r, "X", "other origin", now.Unix()+1), testIdentity(t), 600); !ok {
		t.Fatal("another origin's copy was not stored")
	}
	if n, err := s.Acknowledge(r, []string{"X"}); err != nil || n != 2 {
		t.Fatalf("Acknowledge = %d, %v", n, err)
	}
}
