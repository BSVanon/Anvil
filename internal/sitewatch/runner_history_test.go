package sitewatch

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestWatchRunnerRecoversBeforeSlowHistory(t *testing.T) {
	f := newRunnerFixture(t, true)
	secondOrigin := point(200)
	f.cfg.Sites[siteB] = SiteConfig{Origin: secondOrigin}
	f.reopen()
	var latestUnavailable atomic.Bool
	var resumeFrom atomic.Int32
	f.runner.cfg.Resolve = func(ctx context.Context, origin string, seq int) (content.VersionLocation, error) {
		if origin == secondOrigin {
			return content.VersionLocation{Outpoint: secondOrigin, ContentOutpoint: secondOrigin}, nil
		}
		if seq == -1 && latestUnavailable.Load() {
			return content.VersionLocation{}, content.ErrNotTracked
		}
		if seq >= 0 {
			resumeFrom.CompareAndSwap(-1, int32(seq))
			delay := time.NewTimer(8 * time.Millisecond)
			defer delay.Stop()
			select {
			case <-ctx.Done():
				return content.VersionLocation{}, ctx.Err()
			case <-delay.C:
			}
		}
		return f.resolve(ctx, origin, seq)
	}
	f.run()
	f.set(2, 0)
	f.run()
	f.assert(New, 1, "", doctor.StatusWarn)
	f.timer(warnPost)
	key := doctor.AlertKey("site", siteA)
	if status, _, ok := f.runner.Delivered(VersionID, key); !ok || status != doctor.StatusWarn {
		t.Fatalf("expected a durable WARN receipt, got %s (present: %t)", status, ok)
	}

	for seq := 0; seq < 63; seq++ {
		f.history[seq] = point(3000 + seq)
	}
	f.runner.cfg.Interval = 200 * time.Millisecond
	f.set(4000, 63)
	f.run()
	if result, err := f.runner.Ack(siteA, f.tip.ContentOutpoint); err != nil || !result.Durable {
		t.Fatalf("ack result = %+v, %v", result, err)
	}
	f.timer(VersionID + "/ok")
	f.assert(Acked, 2, "", doctor.StatusOK)
	if row := f.runner.DoctorResults()[1]; row.Status != doctor.StatusOK {
		t.Fatalf("second site's latest read was starved by history: %+v", row)
	}
	first, complete := f.runner.ContentHistory(siteA)
	if len(first) <= 1 || complete {
		t.Fatalf("first pass history contains %d outpoints, complete = %t", len(first), complete)
	}

	latestUnavailable.Store(true)
	f.run()
	if history, complete := f.runner.ContentHistory(siteA); len(history) != 0 || complete {
		t.Fatalf("unavailable site reported %d history outpoints, complete = %t", len(history), complete)
	}
	latestUnavailable.Store(false)
	resumeFrom.Store(-1)
	f.run()
	history, complete := f.runner.ContentHistory(siteA)
	if got, want := int(resumeFrom.Load()), 63-len(first); got != want {
		t.Fatalf("history resumed at sequence %d after an unavailable pass, want %d", got, want)
	}
	for range 10 {
		if complete {
			break
		}
		f.run()
		history, complete = f.runner.ContentHistory(siteA)
	}
	if !complete || len(history) != 64 {
		t.Fatalf("resumed history contains %d outpoints, complete = %t", len(history), complete)
	}
	for _, outpoint := range f.history {
		if _, ok := history[outpoint]; !ok {
			t.Fatalf("resumed history is missing %s", outpoint)
		}
	}
	f.timer()

	f.set(3000+58, 58)
	f.run()
	f.assert(New, 3, "", doctor.StatusWarn)
	history, _ = f.runner.ContentHistory(siteA)
	if _, ok := history[point(4000)]; ok {
		t.Fatal("rollback retained the superseded tip in history")
	}
}
