package channels

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// fakeEarnings stands in for the earnings pot: it answers with err and counts
// the attempts.
type fakeEarnings struct {
	err   error
	calls int
}

func (e *fakeEarnings) InternalizeClose(context.Context, *Record) error {
	e.calls++
	return e.err
}

type earningsLog struct {
	countingHandler
	out bytes.Buffer
}

func (h *earningsLog) Handle(ctx context.Context, record slog.Record) error {
	_ = h.countingHandler.Handle(ctx, record)
	return h.Handler.Handle(ctx, record)
}

// closedWithEarnings walks a fresh channel to closed with its proof held, with
// the scheduler wired to sink, and runs the first settling pass at tip 142.
func closedWithEarnings(t *testing.T, sink *fakeEarnings) (*channelFixture, *Scheduler, *earningsLog) {
	t.Helper()
	f := activeChannelFixture(t)
	logs := &earningsLog{}
	logs.Handler = slog.NewTextHandler(&logs.out, nil)
	scheduler := NewScheduler(f.service, &fakeBroadcaster{}, SchedulerOptions{Logger: slog.New(logs), Earnings: sink})
	f.accept(1, 100)
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	f.proofs.beef = closeProof(t, f, 141)
	f.chain.height = 142
	scheduler.Pass(f.ctx)
	if record, _ := f.store.Get(f.channelID); record.State != StateClosed {
		t.Fatalf("after the proof: state %s", record.State)
	}
	return f, scheduler, logs
}

// A conclusive refusal from the earnings wallet is tried once: the record
// carries a durable mark, one warning is logged, later passes skip it, and the
// doctor and stats counts carry it (CH2-C3).
func TestEarningsRefusalIsMarkedOnceAndNotRetried(t *testing.T) {
	sink := &fakeEarnings{err: anvilwallet.ErrBasketOutputRefused}
	f, scheduler, logs := closedWithEarnings(t, sink)
	record, _ := f.store.Get(f.channelID)
	if sink.calls != 1 || !record.EarningsRefused || record.EarningsInserted || logs.warnings.Load() != 1 {
		t.Fatalf("after the refusal: %d attempts, refused %v, inserted %v, %d warnings",
			sink.calls, record.EarningsRefused, record.EarningsInserted, logs.warnings.Load())
	}
	if out := logs.out.String(); strings.Contains(out, f.channelID) ||
		!strings.Contains(out, "the earnings wallet refused the channel close output") {
		t.Errorf("earnings refusal diagnostic: %q", out)
	}
	for _, tip := range []uint32{142, 143, 144} {
		f.chain.height = tip
		scheduler.Pass(f.ctx)
	}
	if sink.calls != 1 || logs.warnings.Load() != 1 {
		t.Fatalf("a refused record was retried: %d attempts, %d warnings", sink.calls, logs.warnings.Load())
	}
	if health := scheduler.Health(); health.EarningsPending != 0 {
		t.Fatalf("a refused record counts as pending: %+v", health)
	}
	counts := f.service.DoctorCounts(f.ctx)
	if counts.EarningsRefused != 1 || counts.Channels != 0 {
		t.Fatalf("doctor counts = %+v, want EarningsRefused 1", counts)
	}
	summary, err := f.service.Describe(f.channelID)
	if err != nil || !summary.EarningsRefused {
		t.Fatalf("operator view = %+v, %v", summary, err)
	}
	// The mark survives a restart from the stored record.
	reopened, err := OpenStore(filepath.Dir(f.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := NewService(f.ctx, f.service.config, reopened, f.nodeWallet, f.chain, f.proofs)
	if err != nil {
		t.Fatal(err)
	}
	if again := restarted.DoctorCounts(f.ctx); again.EarningsRefused != 1 {
		t.Fatalf("after a restart: %+v", again)
	}
}

// A transient error is not a refusal: the record stays unmarked and the next
// pass tries again, and the insertion succeeds once the pot answers.
func TestTransientEarningsErrorIsRetried(t *testing.T) {
	const storePath = "/private/earnings/store"
	sink := &fakeEarnings{err: errors.New("storage busy: " + storePath)}
	f, scheduler, logs := closedWithEarnings(t, sink)
	record, _ := f.store.Get(f.channelID)
	if sink.calls != 1 || record.EarningsRefused || record.EarningsInserted {
		t.Fatalf("after a transient error: %d attempts, refused %v, inserted %v", sink.calls, record.EarningsRefused, record.EarningsInserted)
	}
	if out := logs.out.String(); strings.Contains(out, f.channelID) || strings.Contains(out, storePath) ||
		!strings.Contains(out, "channel close output not yet in earnings; retrying") || !strings.Contains(out, "error_class=other") {
		t.Errorf("earnings retry diagnostic: %q", out)
	}
	if health := scheduler.Health(); health.EarningsPending != 1 {
		t.Fatalf("health after a transient error: %+v", health)
	}
	f.chain.height = 143
	scheduler.Pass(f.ctx)
	if sink.calls != 2 || logs.warnings.Load() != 2 {
		t.Fatalf("a transient error was not retried: %d attempts, %d warnings", sink.calls, logs.warnings.Load())
	}
	sink.err = nil
	f.chain.height = 144
	scheduler.Pass(f.ctx)
	record, _ = f.store.Get(f.channelID)
	if sink.calls != 3 || !record.EarningsInserted || record.EarningsRefused {
		t.Fatalf("after the pot accepts: %d attempts, inserted %v, refused %v", sink.calls, record.EarningsInserted, record.EarningsRefused)
	}
	if counts := f.service.DoctorCounts(f.ctx); counts.EarningsRefused != 0 {
		t.Fatalf("doctor counts after success = %+v", counts)
	}
}
