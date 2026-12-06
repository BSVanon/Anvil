package channels

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// K3 (the review's probe): with max_channels=1 a closed channel still holds
// its slot until terminal_keep_blocks have passed since its close confirmed
// (at 141, kept 144 blocks: retired at 285); then the slot is free and the
// record is gone from memory and disk.
func TestTerminalRecordHoldsItsSlotUntilTheKeepPassesThenRetires(t *testing.T) {
	f, _, _ := closedWithEarnings(t, &fakeEarnings{})
	f.service.config.MaxChannels = 1
	if _, err := f.service.Open(f.ctx, nextOpen(f.record, "46", 200)); ErrorCode(err) != CodeTooMany {
		t.Fatalf("open beside a closed channel = %v, want %s", err, CodeTooMany)
	}
	if record, _ := f.store.Get(f.channelID); record.CloseConfirmedHeight != 141 {
		t.Fatalf("close confirmed height = %d, want 141", record.CloseConfirmedHeight)
	}
	f.chain.height = 284
	if _, err := f.service.Open(f.ctx, nextOpen(f.record, "46", 350)); ErrorCode(err) != CodeTooMany {
		t.Fatalf("open one block before the keep passes = %v, want %s", err, CodeTooMany)
	}
	f.chain.height = 285
	if _, err := f.service.Open(f.ctx, nextOpen(f.record, "46", 350)); err != nil {
		t.Fatalf("open after the keep passed: %v", err)
	}
	assertChannelDeleted(t, f, f.channelID)
	if _, err := os.Stat(filepath.Join(f.store.dir, nextOpen(f.record, "46", 350).ChannelID+".json")); err != nil {
		t.Fatalf("the new channel is not stored: %v", err)
	}
}

// K3: the scheduler pass retires a terminal record too, with no open needed,
// and doctor counts show the terminal records until then.
func TestSchedulerPassRetiresTerminalRecordsAndDoctorCountsThem(t *testing.T) {
	f, scheduler, _ := closedWithEarnings(t, &fakeEarnings{})
	if counts := f.service.DoctorCounts(f.ctx); counts.Terminal != 1 || counts.Channels != 0 {
		t.Fatalf("doctor counts before the keep = %+v, want Terminal 1", counts)
	}
	f.chain.height = 285
	scheduler.Pass(f.ctx)
	assertChannelDeleted(t, f, f.channelID)
	if counts := f.service.DoctorCounts(f.ctx); counts.Terminal != 0 {
		t.Fatalf("doctor counts after retirement = %+v", counts)
	}
}

// K3: a record still owing its earnings insertion, and a write-uncertain
// record, are never deleted however far the tip has gone.
func TestOwedOrWriteUncertainTerminalRecordIsNeverRetired(t *testing.T) {
	sink := &fakeEarnings{err: errors.New("earnings wallet unreachable")}
	f, scheduler, _ := closedWithEarnings(t, sink)
	f.chain.height = 10_000
	scheduler.Pass(f.ctx)
	if _, ok := f.store.Get(f.channelID); !ok {
		t.Fatal("a closed record that still owes its earnings insertion was retired")
	}
	f2, scheduler2, _ := closedWithEarnings(t, &fakeEarnings{})
	f2.store.mu.Lock()
	f2.store.poisoned[f2.channelID] = poisonWrite
	f2.store.mu.Unlock()
	f2.chain.height = 10_000
	scheduler2.Pass(f2.ctx)
	if _, ok := f2.store.admissionEntry(f2.channelID); !ok {
		t.Fatal("a write-uncertain record was retired")
	}
	if _, err := os.Stat(filepath.Join(f2.store.dir, f2.channelID+".json")); err != nil {
		t.Fatalf("a write-uncertain record's file is gone: %v", err)
	}
}

// K3: fresh opens that fail to write count against max_channels as
// write-uncertain ids, and the open at the limit is refused before any signature.
func TestFailedFreshOpensStopAtMaxChannelsWithNoFurtherSignature(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.service.config.MaxChannels = 3 // the fixture's own record plus two more
	counter := &countingChannelWallet{KeyWallet: f.nodeWallet}
	f.service.wallet = counter
	f.store.writeFailure = func() error { return errors.New("disk full") }
	for _, id := range []string{"46", "47"} {
		if _, err := f.service.Open(f.ctx, nextOpen(f.record, id, 150)); ErrorCode(err) != CodeUnavailable {
			t.Fatalf("open %s under a write error = %v, want %s", id, err, CodeUnavailable)
		}
	}
	if _, err := f.service.Open(f.ctx, nextOpen(f.record, "48", 150)); ErrorCode(err) != CodeTooMany {
		t.Fatalf("open at the limit = %v, want %s", err, CodeTooMany)
	}
	if counter.signatures != 2 {
		t.Fatalf("%d signatures made, want 2: the refused open must not sign", counter.signatures)
	}
	if orphans := f.store.poisonedOrphans(); orphans != 2 {
		t.Fatalf("write-uncertain ids = %d, want 2", orphans)
	}
}
