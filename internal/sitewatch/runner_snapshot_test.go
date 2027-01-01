package sitewatch

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

func watchWithDeliveredWarning(t *testing.T) *runnerFixture {
	t.Helper()
	f := newRunnerFixture(t, true)
	f.run()
	f.set(2, 0)
	f.run()
	f.timer(warnPost)
	return f
}

func notTracked(context.Context, string, int) (content.VersionLocation, error) {
	return content.VersionLocation{}, content.ErrNotTracked
}

func settleAndLoseTracker(f *runnerFixture) {
	f.t.Helper()
	if _, err := f.runner.Ack(siteA, point(2)); err != nil {
		f.t.Fatal(err)
	}
	f.runner.cfg.Resolve = notTracked
	f.run()
	f.assert(Unavailable, 1, "not_tracked", doctor.StatusSkipped)
}

func TestWatchTimerKeepsSkippedSnapshot(t *testing.T) {
	f := watchWithDeliveredWarning(t)
	settleAndLoseTracker(f)
	snapshot := f.runner.rowSnapshot
	first := true
	f.runner.rowSnapshot = func() []Version {
		versions := snapshot()
		if first {
			first = false
			// Confirm epoch 2 while the timer holds the skipped epoch 1 sample.
			f.runner.cfg.Resolve = f.resolve
			f.set(3, 0)
			f.run()
		}
		return versions
	}
	f.timer()
	f.assert(New, 2, "", doctor.StatusWarn)
	f.timer(warnPost)
}

func TestWatchWorkerKeepsWarningSnapshot(t *testing.T) {
	f := watchWithDeliveredWarning(t)
	f.set(3, 0)
	f.run()
	want := f.row()
	snapshot := f.runner.rowSnapshot
	sampled, resume := make(chan struct{}), make(chan struct{})
	f.runner.rowSnapshot = func() []Version {
		versions := snapshot()
		close(sampled)
		<-resume
		return versions
	}
	deliver := f.runner.cfg.Deliver
	f.runner.cfg.Deliver = func(ctx context.Context, current func() doctor.Result) {
		deliver(ctx, func() doctor.Result {
			row := current()
			if !reflect.DeepEqual(row, want) {
				t.Errorf("worker row = %+v, want sampled row %+v", row, want)
			}
			return row
		})
	}
	f.runner.queueDelivery(siteA, t.Context())
	<-sampled
	f.runner.cfg.Resolve = notTracked
	f.run()
	_, err := f.runner.Ack(siteA, point(3))
	close(resume)
	f.runner.waitForDelivery()
	if err != nil {
		t.Fatal(err)
	}
	f.posts(f.hook, warnPost)
}

func TestWatchRowsUsePublishedSnapshots(t *testing.T) {
	f := watchWithDeliveredWarning(t)
	settleAndLoseTracker(f)
	r := f.runner
	snapshot := r.rowSnapshot
	var want doctor.Result // both W0 paths hold the same notifier lock
	var samples, checked, workers int
	r.rowSnapshot = func() []Version {
		versions := snapshot()
		version := versions[0]
		want = versionRow(version)
		samples++
		// Unwritten passes can enqueue another delivery. Bound the writes so
		// those evaluations can drain even when they overlap an ack.
		if samples > 12 {
			return versions
		}
		var writers sync.WaitGroup
		writers.Go(func() {
			f.set(2+samples, 0)
			f.tip.Pending = samples%2 != 0
			r.cfg.Resolve = f.resolve
			if samples%3 == 0 {
				r.cfg.Resolve = notTracked
			}
			f.run()
		})
		writers.Go(func() {
			if _, err := r.Ack(siteA, version.Latest); err != nil && !errors.Is(err, ErrWatchAckStale) {
				t.Errorf("overlapping ack: %v", err)
			}
		})
		writers.Wait()
		return versions
	}
	check := func(row doctor.Result) {
		checked++
		if samples != checked {
			t.Errorf("snapshot loads = %d after %d rows", samples, checked)
		}
		if !reflect.DeepEqual(row, want) {
			t.Errorf("row = %+v, want published snapshot row %+v", row, want)
		}
	}
	collected := make(chan struct{}, 1)
	n := opsalert.New(opsalert.Config{WebhookURL: f.hook.url, EvalInterval: time.Millisecond},
		func(context.Context) []doctor.Result {
			rows := r.DoctorResults()
			check(rows[0])
			select {
			case collected <- struct{}{}:
			default:
			}
			return rows
		}, opsalert.WithDeliveryStore(r.Store), opsalert.WithClock(f.cfg.Now))
	r.cfg.Deliver = func(ctx context.Context, current func() doctor.Result) {
		n.EvaluateCurrent(ctx, func() doctor.Result {
			row := current()
			check(row)
			workers++
			return row
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		n.Run(ctx)
		close(done)
	}()
	<-collected
	for range 8 {
		r.queueDelivery(siteA, ctx)
		r.waitForDelivery()
	}
	cancel()
	<-done
	r.waitForDelivery()
	if workers < 8 || checked <= workers {
		t.Fatalf("got %d worker rows and %d total, want at least 8 worker rows and one timer row", workers, checked)
	}
}
