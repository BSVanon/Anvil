package channels

import (
	"testing"
	"time"
)

// timedChain is the fixture chain with a tip header time, as the header store gives.
type timedChain struct {
	*testChain
	mined time.Time
}

func (c *timedChain) TipTime() (time.Time, error) { return c.mined, nil }

// staleFixture is an active channel with update (1,100), due at 140, on a tip
// frozen at 139 whose header was mined at the returned base time. The service
// clock is the returned pointer.
func staleFixture(t *testing.T) (*channelFixture, *Scheduler, *fakeBroadcaster, *time.Time) {
	t.Helper()
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	f.accept(1, 100)
	base := time.Unix(1_800_000_000, 0)
	clock := base
	f.service.chain = &timedChain{testChain: f.chain, mined: base}
	f.service.now = func() time.Time { return clock }
	f.chain.height = 139
	return f, scheduler, broadcaster, &clock
}

// K1(a): a frozen header sync still closes on time. The probe: active (1,100),
// tip frozen at 139, due 140, the clock advancing; the close goes out from the
// estimate and a later (2,200) is refused.
func TestFrozenTipStillClosesOnTimeFromTheHeightEstimate(t *testing.T) {
	f, scheduler, broadcaster, clock := staleFixture(t)
	*clock = clock.Add(time.Minute)
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 0 {
		t.Fatalf("closed before the estimate reached the due height: %d broadcasts", broadcaster.count())
	}
	*clock = clock.Add(5 * time.Minute) // tip header is now 6 minutes old: estimate 139 + 1 = 140
	scheduler.Pass(f.ctx)
	record, _ := f.store.Get(f.channelID)
	if record.State != StateClosing || broadcaster.count() != 1 {
		t.Fatalf("frozen tip at the estimated due height: state %s, %d broadcasts", record.State, broadcaster.count())
	}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)}); err == nil {
		t.Fatal("an update was accepted after the close went out")
	}
}

// K1(b): a tip older than channels.stale_tip_minutes refuses a paid update
// before it is recorded, with temporarily-unavailable, and a fresh tip accepts.
func TestStaleTipRefusesAPaidUpdateBeforeItIsRecorded(t *testing.T) {
	f, _, _, clock := staleFixture(t)
	*clock = clock.Add(91 * time.Minute)
	_, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)})
	if ErrorCode(err) != CodeUnavailable {
		t.Fatalf("update on a stale tip = %v, want %s", err, CodeUnavailable)
	}
	if record, _ := f.store.Get(f.channelID); record.LastSequence != 1 || record.LastAmount != 100 {
		t.Fatalf("the refused update was recorded: seq %d amount %d", record.LastSequence, record.LastAmount)
	}
	if stale, age := f.service.TipStale(); !stale || age != 91 {
		t.Fatalf("TipStale = %v, %d minutes", stale, age)
	}
	f.service.chain.(*timedChain).mined = *clock // a fresh tip arrives
	f.accept(2, 200)
}

// K1: the doctor counts show the stale tip and its age, and count a frozen-tip
// channel as overdue once the estimate reaches its due height.
func TestDoctorCountsShowAStaleTipAndTheEstimatedOverdue(t *testing.T) {
	f, _, _, clock := staleFixture(t)
	if counts := f.service.DoctorCounts(f.ctx); counts.TipStale || counts.Overdue != 0 {
		t.Fatalf("fresh tip: %+v", counts)
	}
	*clock = clock.Add(91 * time.Minute)
	counts := f.service.DoctorCounts(f.ctx)
	if !counts.TipStale || counts.TipAgeMinutes != 91 || counts.Overdue != 1 {
		t.Fatalf("stale tip: stale=%v age=%d overdue=%d", counts.TipStale, counts.TipAgeMinutes, counts.Overdue)
	}
}
