package messaging

import (
	"testing"
	"time"
)

// An acknowledgement tombstone is live, and a forwarded copy accepted, over
// max(ttl_seconds, 3600) seconds: at exactly that age both still hold, one
// second later both are gone.
func TestAckWindowIsAtLeastAnHourAndEdgeIsInclusive(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ttl    int64
		window int64
	}{
		{"small ttl_seconds", 60, 3600},
		{"ttl_seconds at the floor", 3600, 3600},
		{"large ttl_seconds", 7200, 7200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := slotStore(t, Options{TTLSeconds: tc.ttl})
			t0 := time.Unix(1_700_000_000, 0)
			now := t0
			s.now = func() time.Time { return now }
			alice, origin := testIdentity(t), testIdentity(t)
			acked, unacked, upTo := testIdentity(t), testIdentity(t), testIdentity(t)

			// A held, acknowledged copy (per-copy tombstone), an unacknowledged
			// one, and an ID acknowledged while not held (up-to tombstone).
			if ok, err := s.Deliver(slotMsg(alice, acked, "A", "x", t0.Unix()), origin); !ok || err != nil {
				t.Fatalf("copy = %v, %v", ok, err)
			}
			if n, err := s.Acknowledge(acked, []string{"A"}); err != nil || n != 1 {
				t.Fatalf("Acknowledge = %d, %v", n, err)
			}
			if n, err := s.Acknowledge(upTo, []string{"B"}); err != nil || n != 0 {
				t.Fatalf("Acknowledge of a missing ID = %d, %v", n, err)
			}

			// Age == window: the copy is accepted, and its tombstone is live.
			now = t0.Add(time.Duration(tc.window) * time.Second)
			if s.ForwardTooOld(t0.Unix()) {
				t.Fatalf("a forward exactly %d s old is too old", tc.window)
			}
			if ok, _ := s.Deliver(slotMsg(alice, acked, "A", "x", t0.Unix()), origin); ok {
				t.Fatal("an acknowledged copy exactly one window old was delivered again")
			}
			if ok, _ := s.Deliver(slotMsg(alice, upTo, "B", "x", t0.Unix()), origin); ok {
				t.Fatal("a copy covered by an up-to tombstone, exactly one window old, was delivered")
			}
			if ok, err := s.Deliver(slotMsg(alice, unacked, "C", "x", t0.Unix()), origin); !ok || err != nil {
				t.Fatalf("an unacknowledged copy exactly one window old = %v, %v; want delivered", ok, err)
			}

			// The bare-ID replay check reads the per-copy tombstone as live too.
			if ok, err := s.ackLiveForTest(acked, "A"); err != nil || !ok {
				t.Fatalf("per-copy tombstone exactly one window old: live = %v, %v", ok, err)
			}

			// Age == window+1: the forward is dropped, and the tombstones are gone
			// (which is why it must be).
			now = now.Add(time.Second)
			if !s.ForwardTooOld(t0.Unix()) {
				t.Fatalf("a forward %d s old is not too old", tc.window+1)
			}
			s.expireAckTombstones()
			if ok, err := s.ackLiveForTest(acked, "A"); err != nil || ok {
				t.Fatalf("tombstone one second past the window: live = %v, %v", ok, err)
			}
			if ok, err := s.ackLiveForTest(upTo, "B"); err != nil || ok {
				t.Fatalf("up-to tombstone one second past the window: live = %v, %v", ok, err)
			}
		})
	}
}

// A forward signed with Timestamp 0 is too old at any time.
func TestForwardTooOldTimestampZero(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 604800})
	if !s.ForwardTooOld(0) {
		t.Fatal("a Timestamp-0 forward is not too old")
	}
}

// The tombstone replay page reads a tombstone as live over the same window.
func TestAckPageKeepsTombstonesOverTheWindow(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 60})
	t0 := time.Unix(1_700_000_000, 0)
	now := t0
	s.now = func() time.Time { return now }
	r := testIdentity(t)
	if _, err := s.Acknowledge(r, []string{"X"}); err != nil {
		t.Fatal(err)
	}
	pages := func() int {
		n := 0
		if err := s.ForEachAcknowledgementPage(r, 10, "", func(e []string) error { n += len(e); return nil }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	now = t0.Add(3600 * time.Second)
	if got := pages(); got != 1 {
		t.Fatalf("entries replayed at age == window = %d, want 1", got)
	}
	now = now.Add(time.Second)
	if got := pages(); got != 0 {
		t.Fatalf("entries replayed one second past the window = %d, want 0", got)
	}
}

// ackLiveForTest reports whether the recipient holds a live acknowledgement
// tombstone of id: the ID's own (up-to) or one of a copy that carries it.
func (s *Store) ackLiveForTest(recipient, id string) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.acknowledgedIDLocked(recipient, id)
}
