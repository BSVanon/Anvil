package sitewatch

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

func requireWatchSignal(t *testing.T, signal <-chan struct{}, wait time.Duration, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(wait):
		t.Fatal(message)
	}
}

func TestWatchPassDuringAckSync(t *testing.T) {
	f := setup(t, false)
	f.cfg.Sites[siteB] = SiteConfig{Origin: point(200)}
	f.latest(siteB, 3)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	block := false
	f.cfg.Write = func(path string, data []byte, opts fsutil.WriteOptions) error {
		opts.Before = func(step fsutil.WriteStep) error {
			if block && step == fsutil.WriteFileSync {
				block = false
				close(entered)
				<-release
			}
			return nil
		}
		return fsutil.WriteFileAtomic(path, data, opts)
	}
	s := f.open()
	f.pass(s, siteA, siteB)
	f.latest(siteA, 2)
	f.pass(s, siteA)
	f.latest(siteA, 4)
	f.latest(siteB, 5)
	r := NewRunner(s, RunnerConfig{Interval: 10 * time.Millisecond,
		Resolve: func(_ context.Context, origin string, seq int) (content.VersionLocation, error) {
			if seq != -1 {
				return content.VersionLocation{}, content.ErrNoVersion
			}
			latest := f.tracker[origin]
			return content.VersionLocation{ContentOutpoint: latest.Outpoint, Seq: latest.Seq}, nil
		}})
	block = true
	acked := make(chan error, 1)
	go func() {
		_, err := s.Ack(siteA, point(2))
		acked <- err
	}()
	requireWatchSignal(t, entered, time.Second, "ack did not reach fsync")
	passed := make(chan struct{})
	go func() {
		r.Pass(t.Context())
		close(passed)
	}()
	requireWatchSignal(t, passed, 55*time.Millisecond, "5 ms pass waited for ack fsync")
	assertVersion(t, s, siteB, New, 1, "state_unwritten")
	unblock()
	if err := <-acked; err != nil {
		t.Fatal(err)
	}
	assertVersion(t, s, siteB, New, 1, "state_unwritten")
	r.Pass(t.Context())
	reopened := f.open()
	assertVersion(t, reopened, siteB, New, 1, "")
	first := reopened.Snapshot()[0]
	if first.Acked != point(2) || first.Latest != point(4) || len(first.Unacked) != 1 {
		t.Fatalf("ack and concurrent observation did not survive: %+v", first)
	}
}

func TestWatchPassDuringNotifierEvaluation(t *testing.T) {
	testWatchPassDuringNotifierEvaluation(t, false)
}

func TestWatchRunnerNoWarningAfterAck(t *testing.T) {
	testWatchPassDuringNotifierEvaluation(t, true)
}

func testWatchPassDuringNotifierEvaluation(t *testing.T, ack bool) {
	t.Helper()
	f := newRunnerFixture(t, true)
	f.run()
	entered, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	collected := false
	n := opsalert.New(opsalert.Config{WebhookURL: f.hook.url, EvalInterval: time.Millisecond},
		func(context.Context) []doctor.Result {
			if collected {
				cancel()
				return nil
			}
			collected = true
			close(entered)
			<-release
			if ack {
				return f.runner.DoctorResults()
			}
			cancel()
			return nil
		}, opsalert.WithDeliveryStore(f.runner.Store), opsalert.WithClock(f.cfg.Now))
	go func() {
		n.Run(ctx)
		close(stopped)
	}()
	requireWatchSignal(t, entered, time.Second, "timer evaluation did not start")
	draining, delivered := make(chan struct{}), make(chan struct{})
	f.runner.cfg.Deliver = func(ctx context.Context, current func() doctor.Result) {
		close(draining)
		n.EvaluateCurrent(ctx, current)
		close(delivered)
	}
	f.runner.cfg.Interval = 10 * time.Millisecond
	f.writer.step = fsutil.WriteFileSync
	f.set(2, 1)
	passed := make(chan struct{})
	go func() {
		f.run()
		close(passed)
	}()
	requireWatchSignal(t, passed, 55*time.Millisecond, "5 ms pass waited for notifier evaluation")
	requireWatchSignal(t, draining, time.Second, "worker did not take the queued warning")
	f.posts(f.hook)
	if ack {
		f.writer.step = ""
		if result, err := f.runner.Ack(siteA, point(2)); err != nil || !result.Durable {
			t.Fatalf("ack result = %+v, %v", result, err)
		}
		f.assert(Acked, 1, "", doctor.StatusOK)
	}
	unblock()
	requireWatchSignal(t, stopped, time.Second, "timer did not finish")
	requireWatchSignal(t, delivered, time.Second, "delivery did not finish")
	if ack {
		f.posts(f.hook)
	} else {
		f.posts(f.hook, warnPost)
	}
}
