package channels

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

type fakeBroadcaster struct {
	mu   sync.Mutex
	raws [][]byte
	fail bool
}

func (b *fakeBroadcaster) BroadcastClose(raw []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail {
		return errors.New("relay down")
	}
	b.raws = append(b.raws, append([]byte(nil), raw...))
	return nil
}

func (b *fakeBroadcaster) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.raws)
}

type countingHandler struct {
	slog.Handler
	warnings atomic.Int64
}

func (h *countingHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		h.warnings.Add(1)
	}
	return nil
}
func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }

type fakeTipFeed struct {
	mu   sync.Mutex
	subs []chan uint32
}

func (f *fakeTipFeed) SubscribeTip(ch chan uint32) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs = append(f.subs, ch)
	return func() {}
}

func (f *fakeTipFeed) announce(height uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.subs {
		ch <- height
	}
}

func scheduledFixture(t *testing.T) (*channelFixture, *Scheduler, *fakeBroadcaster, *countingHandler) {
	t.Helper()
	fixture := activeChannelFixture(t)
	broadcaster := &fakeBroadcaster{}
	logs := &countingHandler{}
	scheduler := NewScheduler(fixture.service, broadcaster, SchedulerOptions{Logger: slog.New(logs)})
	return fixture, scheduler, broadcaster, logs
}

func (f *channelFixture) accept(seq, amount uint64) {
	f.t.Helper()
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: seq, Amount: amount, Signature: f.signature(amount)}); err != nil {
		f.t.Fatalf("accept update %d/%d: %v", seq, amount, err)
	}
}

// closeProof makes the stored close transaction confirmed at height on the
// fixture chain and returns its Atomic BEEF, as the proof source would serve it.
func closeProof(t *testing.T, f *channelFixture, height uint32) []byte {
	t.Helper()
	record, _ := f.store.Get(f.channelID)
	tx, err := transaction.NewTransactionFromHex(record.CloseTx)
	if err != nil {
		t.Fatal(err)
	}
	setProof(tx, height)
	f.chain.roots[height] = *tx.TxID()
	beef, err := tx.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	return beef
}

func TestSchedulerClosesAtDueHeightAndRebroadcastsUntilProof(t *testing.T) {
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	f.accept(1, 100)
	f.chain.height = 139 // due = L − M = 150 − 10 = 140
	scheduler.Pass(f.ctx)
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || broadcaster.count() != 0 {
		t.Fatalf("before the due height: state %s, %d broadcasts", record.State, broadcaster.count())
	}
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	record, _ := f.store.Get(f.channelID)
	if record.State != StateClosing || record.CloseTx == "" || broadcaster.count() != 1 {
		t.Fatalf("at the due height: state %s closeTx=%d bytes, %d broadcasts", record.State, len(record.CloseTx), broadcaster.count())
	}
	closeTx, err := transaction.NewTransactionFromHex(record.CloseTx)
	if err != nil || closeTx.TxID().String() != record.CloseTxID || !bytes.Equal(closeTx.Bytes(), broadcaster.raws[0]) {
		t.Fatalf("close txid %s does not name the broadcast bytes (%v)", record.CloseTxID, err)
	}
	if len(closeTx.Outputs) != 2 || closeTx.Outputs[0].Satoshis != 100 || closeTx.Outputs[1].Satoshis != 10_000-100-100 || closeTx.Version != 1 || closeTx.LockTime != 0 {
		t.Fatalf("close is not the latest split: %+v", closeTx.Outputs)
	}
	if _, err := f.service.AcceptUpdate(f.ctx, Update{ChannelID: f.channelID, Sequence: 2, Amount: 200, Signature: f.signature(200)}); ErrorCode(err) != CodeClosed {
		t.Fatalf("update after the close = %v, want %s", err, CodeClosed)
	}
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 1 {
		t.Fatalf("a second pass in the same block rebroadcast: %d", broadcaster.count())
	}
	f.chain.height = 141
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 2 || !bytes.Equal(broadcaster.raws[0], broadcaster.raws[1]) {
		t.Fatalf("next block: %d broadcasts, same bytes %v", broadcaster.count(), broadcaster.count() == 2 && bytes.Equal(broadcaster.raws[0], broadcaster.raws[1]))
	}
	f.proofs.beef = closeProof(t, f, 141)
	f.chain.height = 142
	scheduler.Pass(f.ctx)
	record, _ = f.store.Get(f.channelID)
	if record.State != StateClosed || len(record.CloseBEEF) == 0 || broadcaster.count() != 2 {
		t.Fatalf("after the proof: state %s, proof %d bytes, %d broadcasts", record.State, len(record.CloseBEEF), broadcaster.count())
	}
	f.chain.height = 143
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 2 {
		t.Fatalf("a closed channel was rebroadcast: %d", broadcaster.count())
	}
}

func TestSchedulerBroadcastFailureIsRetriedNotDropped(t *testing.T) {
	f, scheduler, broadcaster, logs := scheduledFixture(t)
	f.accept(1, 100)
	broadcaster.fail = true
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	record, _ := f.store.Get(f.channelID)
	if record.State != StateClosing || record.CloseTx == "" || broadcaster.count() != 0 || logs.warnings.Load() == 0 {
		t.Fatalf("failed broadcast: state %s closeTx=%d bytes, %d broadcasts, %d warnings", record.State, len(record.CloseTx), broadcaster.count(), logs.warnings.Load())
	}
	broadcaster.fail = false
	f.chain.height = 141
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 1 {
		t.Fatalf("retry at the next block: %d broadcasts", broadcaster.count())
	}
	closeTx, _ := transaction.NewTransactionFromHex(record.CloseTx)
	if !bytes.Equal(closeTx.Bytes(), broadcaster.raws[0]) {
		t.Fatal("the retry did not send the stored bytes")
	}
}

func TestSchedulerResumesAStoredCloseAfterRestart(t *testing.T) {
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	f.accept(1, 100)
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 1 {
		t.Fatalf("first broadcast: %d", broadcaster.count())
	}
	restarted, err := NewService(f.ctx, f.service.config, f.store, f.nodeWallet, f.chain, f.proofs)
	if err != nil {
		t.Fatal(err)
	}
	again := &fakeBroadcaster{}
	resumed := NewScheduler(restarted, again, SchedulerOptions{})
	f.chain.height = 141
	resumed.Pass(f.ctx)
	if again.count() != 1 || !bytes.Equal(again.raws[0], broadcaster.raws[0]) {
		t.Fatalf("after restart: %d broadcasts, same bytes %v", again.count(), again.count() == 1 && bytes.Equal(again.raws[0], broadcaster.raws[0]))
	}
	f.proofs.beef = closeProof(t, f, 141)
	f.chain.height = 142
	resumed.Pass(f.ctx)
	if record, _ := f.store.Get(f.channelID); record.State != StateClosed {
		t.Fatalf("after restart and proof: %s", record.State)
	}
}

func TestSchedulerNeverClosesAChannelWithoutAnUpdate(t *testing.T) {
	f, scheduler, broadcaster, _ := scheduledFixture(t)
	for _, height := range []uint32{140, 150, 151} {
		f.chain.height = height
		scheduler.Pass(f.ctx)
	}
	if record, _ := f.store.Get(f.channelID); record.State != StateActive || broadcaster.count() != 0 {
		t.Fatalf("channel without an update: state %s, %d broadcasts", record.State, broadcaster.count())
	}
}

func TestSchedulerAlarmsOncePerBlockUnderSixBlocksToLock(t *testing.T) {
	f, scheduler, broadcaster, logs := scheduledFixture(t)
	f.accept(1, 100)
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	if broadcaster.count() != 1 || logs.warnings.Load() != 0 {
		t.Fatalf("close: %d broadcasts, %d warnings", broadcaster.count(), logs.warnings.Load())
	}
	f.chain.height = 144 // six blocks remain: no alarm yet
	scheduler.Pass(f.ctx)
	if health := scheduler.Health(); health.NearLockUnconfirmed != 0 || logs.warnings.Load() != 0 {
		t.Fatalf("six blocks left: %+v, %d warnings", health, logs.warnings.Load())
	}
	f.chain.height = 145
	scheduler.Pass(f.ctx)
	scheduler.Pass(f.ctx)
	if health := scheduler.Health(); health.NearLockUnconfirmed != 1 || logs.warnings.Load() != 1 {
		t.Fatalf("five blocks left, two passes: %+v, %d warnings", health, logs.warnings.Load())
	}
	f.chain.height = 146
	scheduler.Pass(f.ctx)
	if logs.warnings.Load() != 2 {
		t.Fatalf("next block: %d warnings", logs.warnings.Load())
	}
	f.proofs.beef = closeProof(t, f, 146)
	f.chain.height = 147
	scheduler.Pass(f.ctx)
	if health := scheduler.Health(); health.NearLockUnconfirmed != 0 || health.Unconfirmed != 0 {
		t.Fatalf("after the proof: %+v", health)
	}
}

func TestSchedulerRunsAPassWhenTheTipFeedAnnouncesABlock(t *testing.T) {
	f := activeChannelFixture(t)
	broadcaster := &fakeBroadcaster{}
	feed := &fakeTipFeed{}
	scheduler := NewScheduler(f.service, broadcaster, SchedulerOptions{Tips: feed, PollInterval: time.Hour})
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	scheduler.Start(ctx)
	defer scheduler.Stop()
	waitFor := func(what string, done func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !done() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !done() {
			t.Fatalf("%s did not happen: health %+v, %d broadcasts", what, scheduler.Health(), broadcaster.count())
		}
	}
	// The startup pass ran at the fixture tip; the health read orders it before the height change below.
	waitFor("the startup pass", func() bool { return scheduler.Health().LastHeight == 100 })
	f.accept(1, 100)
	f.chain.height = 140
	feed.announce(140)
	waitFor("the tip-fed close", func() bool {
		health := scheduler.Health()
		return broadcaster.count() == 1 && health.Running && health.LastHeight == 140
	})
}
