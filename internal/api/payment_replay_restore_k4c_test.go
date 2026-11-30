package api

import (
	"testing"
	"time"
)

// A BRC-121 payment accepted while the durable record was unavailable already
// holds a slot when recovery restores the direct records, so restore must
// count it against capacity: the ring never holds more than capacity, the
// snapshot never repeats a record, and the record restore could not keep
// fails closed.
func TestDirectPaymentReplayRestoreCountsEntriesAlreadyHeld(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	s := newPaymentReplaySet(directPaymentReplayWindow, 4, clock, func() uint32 { return 800_000 })

	brc := replayTxID(9001)
	if s.claim(brc) != replayClaimed {
		t.Fatal("BRC-121 claim refused")
	}
	s.end(brc, true)

	records := make([]persistedPaymentReplay, 4)
	for i := range records {
		records[i] = persistedPaymentReplay{txid: replayTxID(9100 + i), acceptedAt: now.Add(time.Duration(i-10) * time.Minute), headerTip: 799_990}
	}
	s.restore(records)

	if s.size > s.capacity {
		t.Fatalf("ring size %d exceeds capacity %d", s.size, s.capacity)
	}
	snap := s.snapshotDirect(0)
	seen := map[[32]byte]bool{}
	for _, r := range snap.records {
		if seen[r.txid] {
			t.Fatalf("snapshot repeats %s", r.txid)
		}
		seen[r.txid] = true
	}
	if len(snap.records) != 3 {
		t.Fatalf("snapshot holds %d direct records, want 3", len(snap.records))
	}
	if got := s.claim(brc); got != replayAccepted {
		t.Fatalf("BRC-121 txid claim = %d, want accepted", got)
	}
	for _, r := range records[:3] {
		if got := s.claim(r.txid); got != replayAccepted {
			t.Fatalf("restored txid claim = %d, want accepted", got)
		}
	}
	if got := s.claim(records[3].txid); got != replayFull {
		t.Fatalf("omitted txid claim = %d, want full (fail closed)", got)
	}
	if got := s.claim(replayTxID(9999)); got != replayFull {
		t.Fatalf("unknown txid claim = %d, want full (fail closed)", got)
	}
}
