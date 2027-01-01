package sitewatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

type runnerFixture struct {
	*fixture
	tip     content.VersionLocation
	history map[int]string
	hook    webhook
	runner  *Runner
}

func newRunnerFixture(t *testing.T, alerting bool) *runnerFixture {
	f := &runnerFixture{fixture: setup(t, alerting), history: make(map[int]string)}
	if alerting {
		f.hook = newWebhook(t, 204)
	}
	f.set(1, 0)
	f.reopen()
	return f
}

func (f *runnerFixture) set(n, seq int) {
	f.tip = content.VersionLocation{Outpoint: point(1000 + n), ContentOutpoint: point(n), Seq: seq}
}

func (f *runnerFixture) resolve(_ context.Context, _ string, seq int) (content.VersionLocation, error) {
	if seq == -1 {
		return f.tip, nil
	}
	outpoint, ok := f.history[seq]
	if !ok {
		return content.VersionLocation{}, content.ErrNoVersion
	}
	return content.VersionLocation{ContentOutpoint: outpoint, Seq: seq}, nil
}

func (f *runnerFixture) reopen() {
	store := f.open()
	cfg := RunnerConfig{Resolve: f.resolve, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if f.cfg.Alerting {
		n := opsalert.New(opsalert.Config{WebhookURL: f.hook.url}, nil,
			opsalert.WithDeliveryStore(store), opsalert.WithClock(f.cfg.Now), opsalert.WithLogf(func(string, ...any) {}))
		cfg.Deliver = n.EvaluateCurrent
	}
	f.runner = NewRunner(store, cfg)
}

func (f *runnerFixture) run()               { f.runner.Pass(f.t.Context()) }
func (f *runnerFixture) row() doctor.Result { return f.runner.DoctorResults()[0] }

func (f *runnerFixture) timer(want ...string) {
	f.t.Helper()
	// Drive one real notifier collection with the runner's doctor snapshot.
	f.notifierPass(f.hook, want...)
}

func (f *runnerFixture) notifierPass(w webhook, want ...string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 2*time.Second)
	defer cancel()
	collections := 0
	n := opsalert.New(opsalert.Config{WebhookURL: w.url, EvalInterval: time.Millisecond},
		func(context.Context) []doctor.Result {
			collections++
			if collections == 2 {
				cancel()
			}
			return f.runner.DoctorResults()
		}, opsalert.WithDeliveryStore(f.runner.Store), opsalert.WithClock(f.cfg.Now), opsalert.WithLogf(func(string, ...any) {}))
	n.Run(ctx)
	if collections != 2 {
		f.t.Fatal("notifier did not finish a collection")
	}
	f.posts(w, want...)
}

func (f *runnerFixture) posts(w webhook, want ...string) {
	f.t.Helper()
	var got []string
	for len(w.posts) != 0 {
		got = append(got, <-w.posts)
	}
	if !reflect.DeepEqual(got, want) {
		f.t.Fatalf("POSTs = %v, want %v", got, want)
	}
}

func (f *runnerFixture) assert(state VersionState, epoch uint64, code doctor.Code, status doctor.Status) {
	f.t.Helper()
	if row := f.row(); row.Fields["state"] != string(state) || row.AlertEpoch() != epoch || row.Code != code || row.Status != status {
		f.t.Fatalf("row = %+v, want %s/%d/%s/%s", row, state, epoch, code, status)
	}
}

func TestWatchRunnerVersions(t *testing.T) {
	f := newRunnerFixture(t, true)
	f.run()
	f.assert(Baseline, 0, "", doctor.StatusOK)
	f.timer()
	f.set(2, 1)
	f.run()
	f.assert(New, 1, "", doctor.StatusWarn)
	f.set(3, 2)
	f.run()
	f.assert(New, 2, "", doctor.StatusWarn)
	f.timer(warnPost)

	f.tip.Outpoint, f.tip.Seq, f.tip.Pending = point(900), 3, true
	f.run()
	f.assert(New, 2, "", doctor.StatusWarn)
	if f.row().Fields["pending"] != true {
		t.Fatal("current tip's pending state was not carried forward")
	}
	f.set(2, 1)
	f.run()
	f.assert(New, 3, "", doctor.StatusWarn)
	if result, err := f.runner.Ack(siteA, point(2)); err != nil || !result.Durable {
		t.Fatalf("ack result = %+v, %v", result, err)
	}
	f.assert(Acked, 3, "", doctor.StatusOK)
	f.set(4, 2)
	f.run()
	f.timer(warnPost)
	f.now = f.now.Add(hold)
	f.run()
	f.assert(Expired, 4, "", doctor.StatusOK)

	for seq := 0; seq < 79; seq++ {
		f.history[seq] = point(3000 + seq)
	}
	f.history[78] = f.history[77]
	f.set(80, 79)
	f.run()
	history, complete := f.runner.ContentHistory(siteA)
	if !complete || len(history) != 63 {
		t.Fatalf("content history size = %d, want 63 distinct outpoints", len(history))
	}
	for seq := 0; seq < 79; seq++ {
		_, found := history[f.history[seq]]
		if found != (seq >= 16) {
			t.Fatalf("historical seq %d present = %t", seq, found)
		}
	}
}

func TestWatchRunnerDeliversUnwrittenTransitionsImmediately(t *testing.T) {
	for _, durableBaseline := range []bool{false, true} {
		t.Run(fmt.Sprintf("durable_baseline_%t", durableBaseline), func(t *testing.T) {
			f := newRunnerFixture(t, true)
			if !durableBaseline {
				f.writer.step = fsutil.WriteFileSync
			}
			f.run()
			f.posts(f.hook)
			f.writer.step = fsutil.WriteFileSync
			f.set(2, 1)
			f.run()
			f.runner.waitForDelivery()
			f.posts(f.hook, warnPost) // The POST arrives before any notifier tick or restart.
			if durableBaseline {
				f.now = f.now.Add(opsalert.AlertMinInterval)
				f.set(1, 0)
				f.run()
				f.runner.waitForDelivery()
				f.posts(f.hook, warnPost)
			}
			f.writer.step = ""
			f.reopen()
			f.run()
			f.assert(Baseline, 0, "", doctor.StatusOK)
			f.timer()
		})
	}
}

func TestWatchRunnerRestartsBeyondHold(t *testing.T) {
	t.Run("all writes fail or receipt write fails", func(t *testing.T) {
		for _, failState := range []bool{false, true} {
			t.Run(fmt.Sprintf("fail_state_%t", failState), func(t *testing.T) {
				f := newRunnerFixture(t, true)
				f.run()
				if failState {
					f.writer.step = fsutil.WriteFileSync
				}
				f.set(2, 1)
				f.run()
				if failState {
					f.runner.waitForDelivery()
					f.posts(f.hook, warnPost)
				} else {
					f.writer.step = fsutil.WriteFileSync
					f.timer(warnPost)
				}
				f.assert(New, 1, "delivery_unwritten", doctor.StatusWarn)
				f.now = f.now.Add(30 * time.Hour)
				f.run()
				f.assert(Expired, 1, "delivery_unwritten", doctor.StatusOK)
				f.writer.step = ""
				f.reopen()
				f.run()
				if !failState {
					f.assert(New, 1, "alert_undelivered", doctor.StatusWarn)
				} else {
					f.assert(New, 1, "", doctor.StatusWarn)
				}
				f.timer(warnPost)
				f.run()
				f.assert(New, 1, "", doctor.StatusWarn)
				f.now = f.now.Add(hold)
				f.run()
				f.assert(Expired, 1, "", doctor.StatusOK)
			})
		}
	})

	t.Run("undelivered and ack outage", func(t *testing.T) {
		f := newRunnerFixture(t, true)
		bad := newWebhook(t, 503)
		f.run()
		f.set(2, 1)
		f.run()
		for _, hours := range []int{10, 20} {
			f.notifierPass(bad, warnPost)
			f.now = f.now.Add(time.Duration(hours) * time.Hour)
			f.reopen()
			f.run()
		}
		f.assert(New, 1, "alert_undelivered", doctor.StatusWarn)
		f.writer.step = fsutil.WriteFileSync
		if _, err := f.runner.Ack(siteA, point(2)); !errors.Is(err, ErrWatchState) {
			t.Fatalf("ack error = %v", err)
		}
		f.assert(New, 1, "alert_undelivered", doctor.StatusWarn)
		f.writer.step = ""
		f.timer(warnPost)
		f.run()
		f.assert(New, 1, "", doctor.StatusWarn)
		f.set(3, 2)
		f.run()
		f.assert(New, 2, "", doctor.StatusWarn) // The older receipt cannot expire this epoch.
		f.now = f.now.Add(hold)
		f.run()
		f.assert(New, 2, "alert_undelivered", doctor.StatusWarn)
		if _, err := f.runner.Ack(siteA, point(2)); !errors.Is(err, ErrWatchAckStale) {
			t.Fatalf("stale ack error = %v", err)
		}
		if _, err := f.runner.Ack(siteA, point(3)); err != nil {
			t.Fatal(err)
		}
		f.reopen()
		f.run()
		if ack, err := f.runner.Ack(siteA, point(3)); err != nil || !ack.Already {
			t.Fatalf("duplicate ack = %+v, %v", ack, err)
		}
		f.assert(Acked, 2, "", doctor.StatusOK)
	})

	t.Run("no webhook", func(t *testing.T) {
		f := newRunnerFixture(t, false)
		f.run()
		f.set(2, 1)
		f.run()
		f.now = f.now.Add(hold)
		f.reopen()
		f.run()
		f.assert(Expired, 1, "", doctor.StatusOK)
		if ack, err := f.runner.Ack(siteA, point(2)); err != nil || !ack.Durable {
			t.Fatalf("expired ack = %+v, %v", ack, err)
		}
		f.assert(Acked, 1, "", doctor.StatusOK)
	})
}
