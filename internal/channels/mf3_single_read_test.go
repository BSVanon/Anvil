package channels

import (
	"sync/atomic"
	"testing"
)

// MF-CH3: a paid request reads the channel's file once, not once for the
// credit check and again for the commit.
func TestPaidRequestReadsTheChannelRecordOnce(t *testing.T) {
	f := activeChannelFixture(t)
	f.accept(1, 100)
	var reads atomic.Int64
	signature := f.signature(200) // the fixture's own read happens before the hook is armed
	f.store.readHook = func() { reads.Add(1) }
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: signature}); err != nil {
		t.Fatal(err)
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("a paid request read the channel file %d times, want 1", got)
	}
	if record, _ := f.store.Get(f.channelID); record.LastSequence != 2 || record.LastAmount != 200 || len(record.DepositBEEF) == 0 || len(record.ConfirmationBEEF) == 0 {
		t.Fatalf("stored record after the paid request: seq %d amount %d, payload lost", record.LastSequence, record.LastAmount)
	}
}

// MF-CH3: a loaded copy that is no longer the stored version is not reused;
// the commit reads the file again.
func TestUpdateFromWithAStaleCopyReadsTheFile(t *testing.T) {
	f := activeChannelFixture(t)
	stale, _ := f.store.Get(f.channelID)
	if _, err := f.store.Update(f.channelID, func(next *Record) error { next.OpenedAt++; return nil }); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int64
	f.store.readHook = func() { reads.Add(1) }
	next, err := f.store.UpdateFrom(f.channelID, stale, func(next *Record) error { return nil })
	if err != nil || reads.Load() != 1 || len(next.ConfirmationBEEF) == 0 {
		t.Fatalf("stale copy: err %v, %d reads", err, reads.Load())
	}
}

// MF-CH3: versions are store-wide. A copy read before its channel was deleted
// and re-inserted under the same ID is not the new record's version, so its
// BEEFs are not adopted.
func TestUpdateFromWithACopyFromBeforeDeleteAndReinsertReadsTheFile(t *testing.T) {
	f := activeChannelFixture(t)
	stale, _ := f.store.Get(f.channelID)
	replacement := cloneRecord(stale)
	replacement.DepositBEEF = append(append([]byte(nil), stale.DepositBEEF...), 0)
	replacement.ConfirmationBEEF = append(append([]byte(nil), stale.ConfirmationBEEF...), 0)
	if err := f.store.Delete(f.channelID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Insert(replacement); err != nil {
		t.Fatal(err)
	}
	// Bring the new record to as many stored updates as the stale copy had seen:
	// a per-record counter would now agree, a store-wide one never does.
	for i := uint64(0); i < stale.payloadGen; i++ {
		if _, err := f.store.Update(f.channelID, func(next *Record) error { next.OpenedAt++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	var reads atomic.Int64
	f.store.readHook = func() { reads.Add(1) }
	next, err := f.store.UpdateFrom(f.channelID, stale, func(next *Record) error { return nil })
	if err != nil || reads.Load() != 1 || len(next.DepositBEEF) != len(replacement.DepositBEEF) {
		t.Fatalf("copy from before delete and re-insert: err %v, %d reads, deposit %d bytes (new record %d)", err, reads.Load(), len(next.DepositBEEF), len(replacement.DepositBEEF))
	}
}
