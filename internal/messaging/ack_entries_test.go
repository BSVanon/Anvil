package messaging

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Private-home ack anti-entropy replays every live tombstone between the
// recipient's homes on each reconnect. It must delete only the acknowledged
// copy, never a fresh resend of the same ID that was accepted afterwards.
func TestHomeAckReplayKeepsFreshResend(t *testing.T) {
	h1 := slotStore(t, Options{})
	h2 := slotStore(t, Options{})
	alice, r := testIdentity(t), testIdentity(t)
	h1Identity, h2Identity := testIdentity(t), testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	h1.now = func() time.Time { return now }
	h2.now = func() time.Time { return now }
	first := slotMsg(alice, r, "X", "first", 0)
	if _, err := h1.Send(first, h1Identity); err != nil {
		t.Fatal(err)
	}
	forwarded := *first
	if ok, err := h2.Deliver(&forwarded, h1Identity); !ok || err != nil {
		t.Fatalf("first forward = %v, %v", ok, err)
	}
	// The recipient acknowledges at H1, which tells H2 with the live entries.
	_, entries, err := h1.AcknowledgeEntries(r, []string{"X"}, h1Identity)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %q, %v", entries, err)
	}
	if n, err := h2.ApplyAcknowledgementEntries(r, entries, h2Identity); err != nil || n != 1 {
		t.Fatalf("live ack at H2 = %d, %v", n, err)
	}
	// Alice sends the same text again, with a new timestamp.
	now = now.Add(5 * time.Second)
	second := slotMsg(alice, r, "X", "second", 0)
	if _, err := h1.Send(second, h1Identity); err != nil {
		t.Fatal(err)
	}
	forwarded = *second
	if ok, err := h2.Deliver(&forwarded, h1Identity); !ok || err != nil {
		t.Fatalf("fresh resend not stored at H2: %v %v", ok, err)
	}
	replay := func(from, to *Store, fromIdentity, toIdentity string) {
		t.Helper()
		if err := from.ForEachAcknowledgementPage(r, 512, fromIdentity, func(entries []string) error {
			_, err := to.ApplyAcknowledgementEntries(r, entries, toIdentity)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	replay(h1, h2, h1Identity, h2Identity)
	replay(h2, h1, h2Identity, h1Identity)
	for name, h := range map[string]*Store{"H1": h1, "H2": h2} {
		got, _ := h.List(r, "b")
		if len(got) != 1 || got[0].Body != "second" {
			t.Fatalf("%s holds %+v, want only the fresh resend", name, got)
		}
	}
	// A replay of the acknowledged message itself is still dropped.
	if ok, _ := h2.Deliver(slotMsg(alice, r, "X", "first", first.Timestamp), h1Identity); ok {
		t.Fatal("a replay of the acknowledged copy was stored")
	}
}

func TestHomeAckOriginTranslationWorksInReverse(t *testing.T) {
	h1 := slotStore(t, Options{})
	h2 := slotStore(t, Options{})
	alice, r := testIdentity(t), testIdentity(t)
	h1Identity, h2Identity := testIdentity(t), testIdentity(t)
	message := slotMsg(alice, r, "X", "body", 0)
	if _, err := h1.Send(message, h1Identity); err != nil {
		t.Fatal(err)
	}
	forwarded := *message
	if ok, err := h2.Deliver(&forwarded, h1Identity); !ok || err != nil {
		t.Fatalf("forward = %v, %v", ok, err)
	}
	_, entries, err := h2.AcknowledgeEntries(r, []string{"X"}, h2Identity)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h1.ApplyAcknowledgementEntries(r, entries, h1Identity); err != nil || n != 1 {
		t.Fatalf("reverse acknowledgement = %d, %v", n, err)
	}
}

func TestHomeAckReplayTranslatesSenderHomeOrigin(t *testing.T) {
	h1 := slotStore(t, Options{})
	h2 := slotStore(t, Options{})
	alice, r := testIdentity(t), testIdentity(t)
	h1Identity, h2Identity := testIdentity(t), testIdentity(t)
	message := slotMsg(alice, r, "X", "body", 0)
	if _, err := h1.Send(message, h1Identity); err != nil {
		t.Fatal(err)
	}
	forwarded := *message
	if ok, err := h2.Deliver(&forwarded, h1Identity); !ok || err != nil {
		t.Fatalf("forward = %v, %v", ok, err)
	}
	if _, err := h1.Acknowledge(r, []string{"X"}); err != nil {
		t.Fatal(err)
	}
	if err := h1.ForEachAcknowledgementPage(r, 10, h1Identity, func(entries []string) error {
		_, err := h2.ApplyAcknowledgementEntries(r, entries, h2Identity)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if held, err := h2.List(r, "b"); err != nil || len(held) != 0 {
		t.Fatalf("copy after replay = %+v, %v", held, err)
	}
}

func TestHomeAckBeforeForwardBlocksOnlyAcknowledgedCopy(t *testing.T) {
	h1 := slotStore(t, Options{})
	h2 := slotStore(t, Options{})
	alice, r := testIdentity(t), testIdentity(t)
	h1Identity, h2Identity := testIdentity(t), testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	h1.now = func() time.Time { return now }
	h2.now = func() time.Time { return now }
	first := slotMsg(alice, r, "X", "first", 0)
	if _, err := h1.Send(first, h1Identity); err != nil {
		t.Fatal(err)
	}
	_, entries, err := h1.AcknowledgeEntries(r, []string{"X"}, h1Identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h2.ApplyAcknowledgementEntries(r, entries, h2Identity); err != nil {
		t.Fatal(err)
	}
	late := *first
	if ok, err := h2.Deliver(&late, h1Identity); ok || err != nil {
		t.Fatalf("late acknowledged forward = %v, %v", ok, err)
	}
	now = now.Add(5 * time.Second)
	fresh := slotMsg(alice, r, "X", "fresh", now.Unix())
	if ok, err := h2.Deliver(fresh, h1Identity); !ok || err != nil {
		t.Fatalf("fresh resend = %v, %v", ok, err)
	}
}

// A page entry is one per acknowledged copy, each once, and carries the slot
// and timestamp.
func TestAcknowledgementPageCarriesPerCopyEntriesOnce(t *testing.T) {
	s := slotStore(t, Options{})
	alice, bob, r, o1, o2 := testIdentity(t), testIdentity(t), testIdentity(t), testIdentity(t), testIdentity(t)
	_, _ = s.Deliver(slotMsg(alice, r, "id", "a", 100), o1)
	_, _ = s.Deliver(slotMsg(bob, r, "id", "b", 100), o2)
	if n, _ := s.Acknowledge(r, []string{"id"}); n != 2 {
		t.Fatalf("ack = %d", n)
	}
	if n, _ := s.Acknowledge(r, []string{"id"}); n != 0 {
		t.Fatalf("second ack = %d", n)
	}
	var got []string
	_ = s.ForEachAcknowledgementPage(r, 10, "", func(e []string) error { got = append(got, e...); return nil })
	// Two per-copy entries (the second ack held nothing, so it adds one
	// up-to entry), none repeated.
	if len(got) != 3 {
		t.Fatalf("entries = %q, want two per-copy entries and one up-to entry", got)
	}
	perCopy := 0
	for _, e := range got {
		if !strings.HasPrefix(e, "id\x00") || !ValidAckEntry(e) {
			t.Fatalf("entry %q is not a valid entry for the ID", e)
		}
		if strings.HasSuffix(e, "\x00100") {
			perCopy++
		}
	}
	if perCopy != 2 || got[0] == got[1] || got[0] == got[2] || got[1] == got[2] {
		t.Fatalf("per-copy entries = %d in %q", perCopy, got)
	}
}

// A bare ID from an older home deletes the copies held when it arrives and
// leaves no tombstone, so a later fresh send of that ID is untouched.
func TestBareAcknowledgementEntryTouchesOnlyCopiesHeldWhenApplied(t *testing.T) {
	s := slotStore(t, Options{})
	alice, r, origin := testIdentity(t), testIdentity(t), testIdentity(t)
	if ok, _ := s.Deliver(slotMsg(alice, r, "X", "held", 100), origin); !ok {
		t.Fatal("not stored")
	}
	if n, err := s.ApplyAcknowledgementEntries(r, []string{"X"}, ""); err != nil || n != 1 {
		t.Fatalf("bare entry = %d, %v", n, err)
	}
	fresh := s.now().Unix() - 1 // signed before the page arrived, received after it
	if ok, err := s.Deliver(slotMsg(alice, r, "X", "later", fresh), origin); !ok || err != nil {
		t.Fatalf("a send after a bare entry = %v %v", ok, err)
	}
	if got, _ := s.List(r, "b"); len(got) != 1 || got[0].Body != "later" {
		t.Fatalf("held = %+v", got)
	}
	if ValidAckEntry("") || ValidAckEntry("a\x00b") || ValidAckEntry(strings.Repeat("x", 300)) {
		t.Fatal("malformed entries must be invalid")
	}
}

// An ID acknowledged at one home while it held no copy is replayed as an
// up-to entry: the other home deletes the old copy, and a fresh send signed
// after the acknowledgement survives every replay.
func TestUpToAcknowledgementEntryDeletesOldCopyKeepsFreshResend(t *testing.T) {
	a := slotStore(t, Options{})
	b := slotStore(t, Options{})
	alice, r, origin := testIdentity(t), testIdentity(t), testIdentity(t)
	if ok, _ := b.Deliver(slotMsg(alice, r, "X", "only at b", 100), origin); !ok {
		t.Fatal("not stored at b")
	}
	if _, entries, err := a.AcknowledgeEntries(r, []string{"X"}, ""); err != nil || len(entries) != 1 {
		t.Fatalf("entries = %q %v", entries, err)
	}
	replay := func() {
		t.Helper()
		if err := a.ForEachAcknowledgementPage(r, 10, "", func(e []string) error {
			_, err := b.ApplyAcknowledgementEntries(r, e, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	replay()
	if got, _ := b.List(r, "b"); len(got) != 0 {
		t.Fatalf("the old copy survived the acknowledgement: %+v", got)
	}
	fresh := a.now().Unix() + 5
	if ok, err := b.Deliver(slotMsg(alice, r, "X", "fresh", fresh), origin); !ok || err != nil {
		t.Fatalf("fresh send = %v %v", ok, err)
	}
	replay()
	if got, _ := b.List(r, "b"); len(got) != 1 || got[0].Body != "fresh" {
		t.Fatalf("a replay touched the fresh send: %+v", got)
	}
}

func TestAcknowledgementIDsAreClientIDsAndFutureUpToIsCapped(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 3600})
	alice, r, origin := testIdentity(t), testIdentity(t), testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	if _, err := s.Acknowledge(r, []string{"X\x009999999999"}); !errors.Is(err, ErrInvalidMessageID) {
		t.Fatalf("NUL acknowledgement ID = %v", err)
	}
	if ok, err := s.Deliver(slotMsg(alice, r, "X", "old", now.Unix()-1), origin); !ok || err != nil {
		t.Fatalf("old copy = %v, %v", ok, err)
	}
	future := strconv.FormatInt(now.Add(24*time.Hour).Unix(), 10)
	if n, err := s.ApplyAcknowledgementEntries(r, []string{"X\x00" + future}, ""); err != nil || n != 1 {
		t.Fatalf("future up-to = %d, %v", n, err)
	}
	now = now.Add(5 * time.Second)
	if ok, err := s.Deliver(slotMsg(alice, r, "X", "fresh", now.Unix()), origin); !ok || err != nil {
		t.Fatalf("fresh copy after capped up-to = %v, %v", ok, err)
	}
}

func TestOlderUpToAcknowledgementKeepsLaterStoredTime(t *testing.T) {
	s := slotStore(t, Options{TTLSeconds: 3600})
	alice, r, origin := testIdentity(t), testIdentity(t), testIdentity(t)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	if _, err := s.Acknowledge(r, []string{"X"}); err != nil {
		t.Fatal(err)
	}
	older := strconv.FormatInt(now.Add(-100*time.Second).Unix(), 10)
	if _, err := s.ApplyAcknowledgementEntries(r, []string{"X\x00" + older}, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Deliver(slotMsg(alice, r, "X", "late", now.Add(-50*time.Second).Unix()), origin); ok || err != nil {
		t.Fatalf("copy between received and stored up-to times = %v, %v", ok, err)
	}
}
