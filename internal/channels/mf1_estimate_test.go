package channels

import (
	"testing"
	"time"
)

// MF-CH1: with the header tip frozen and a first close broadcast accepted but
// never mined, the once-per-block resend runs on the height estimate.
func TestFrozenTipResendsAnUnminedCloseOnTheEstimate(t *testing.T) {
	f, scheduler, broadcaster, clock := staleFixture(t)
	*clock = clock.Add(6 * time.Minute) // estimate 140: due, first broadcast
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 1 {
		t.Fatalf("first broadcast: %d", broadcaster.count())
	}
	*clock = clock.Add(5 * time.Minute) // estimate 142: a new estimated block
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 2 {
		t.Fatalf("no resend on the estimate with the tip frozen: %d broadcasts", broadcaster.count())
	}
	scheduler.Pass(f.ctx) // same estimate: once per block
	if broadcaster.count() != 2 {
		t.Fatalf("resent twice within one estimated block: %d", broadcaster.count())
	}
}

// MF-CH1: the overdue alarm fires on the estimate when the frozen tip alone is
// still more than 5 blocks short of the refund lock.
func TestFrozenTipAlarmsOnTheEstimate(t *testing.T) {
	f, scheduler, _, logs := scheduledFixture(t)
	f.accept(1, 100)
	base := time.Unix(1_800_000_000, 0)
	clock := base
	f.service.chain = &timedChain{testChain: f.chain, mined: base}
	f.service.now = func() time.Time { return clock }
	f.chain.height = 139
	clock = base.Add(6 * time.Minute)
	scheduler.Pass(f.ctx)
	if logs.warnings.Load() != 0 {
		t.Fatalf("alarm too early: %d", logs.warnings.Load())
	}
	clock = base.Add(35 * time.Minute) // estimate 139 + 7 = 146, lock 150
	scheduler.Pass(f.ctx)
	if health := scheduler.Health(); health.NearLockUnconfirmed != 1 || logs.warnings.Load() != 1 {
		t.Fatalf("no alarm on the estimate: %+v, %d warnings", health, logs.warnings.Load())
	}
}
