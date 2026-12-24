package messaging

import (
	"bytes"
	"testing"
	"time"
)

// The (recipient, ID) pointer names the first message to take an ID. When a
// newer send replaces the copy it names, the pointer follows to the new copy;
// when it names another origin's copy, a replacement leaves it alone.
func TestSupersedeRepointsTheRecipientIDPointer(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 3600})
	alice, r := testIdentity(t), testIdentity(t)
	originA, originB := testIdentity(t), testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	pointer := func() []byte {
		t.Helper()
		primary, err := s.db.Get(indexKey(r, "X"), nil)
		if err != nil {
			t.Fatalf("the (recipient, ID) pointer is gone: %v", err)
		}
		return primary
	}
	slotPrimary := func(origin string, ts int64) []byte {
		t.Helper()
		record := &StoredMessage{Message: *slotMsg(alice, r, "X", "", ts), AttestedBy: origin}
		primary, err := s.db.Get(recordSlotKey(record), nil)
		if err != nil {
			t.Fatalf("slot of %s missing: %v", origin, err)
		}
		return primary
	}
	if ok, err := s.DeliverCopy(slotMsg(alice, r, "X", "a1", now.Unix()), originA, 600); !ok || err != nil {
		t.Fatalf("first copy = %v, %v", ok, err)
	}
	first := pointer()
	now = now.Add(5 * time.Second)
	if ok, err := s.DeliverCopy(slotMsg(alice, r, "X", "a2", now.Unix()), originA, 600); !ok || err != nil {
		t.Fatalf("replacing copy = %v, %v", ok, err)
	}
	if got := pointer(); bytes.Equal(got, first) || !bytes.Equal(got, slotPrimary(originA, now.Unix())) {
		t.Fatalf("pointer after the replacement = %x, want the new copy %x (old %x)", got, slotPrimary(originA, now.Unix()), first)
	}
	// Another origin's copy keeps its own slot; replacing it leaves the
	// pointer on the first origin's copy.
	if ok, err := s.DeliverCopy(slotMsg(alice, r, "X", "b1", now.Unix()), originB, 600); !ok || err != nil {
		t.Fatalf("other origin's copy = %v, %v", ok, err)
	}
	held := pointer()
	now = now.Add(5 * time.Second)
	if ok, err := s.DeliverCopy(slotMsg(alice, r, "X", "b2", now.Unix()), originB, 600); !ok || err != nil {
		t.Fatalf("other origin's replacing copy = %v, %v", ok, err)
	}
	if got := pointer(); !bytes.Equal(got, held) {
		t.Fatalf("pointer moved to %x when another origin's copy was replaced, want %x", got, held)
	}
}
