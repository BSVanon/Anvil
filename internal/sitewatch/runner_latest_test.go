package sitewatch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

func TestWatchLatestWithPinnedHistory(t *testing.T) {
	f := newRunnerFixture(t, true)
	f.runner.cfg.Interval = 80 * time.Millisecond
	f.set(1, 1)
	release := make(chan struct{})
	defer close(release)
	var latestCalls, historyCalls atomic.Int32
	f.runner.cfg.Resolve = func(ctx context.Context, origin string, seq int) (content.VersionLocation, error) {
		if seq >= 0 {
			historyCalls.Add(1)
			<-release
			return content.VersionLocation{ContentOutpoint: point(9)}, nil
		}
		latestCalls.Add(1)
		return f.resolve(ctx, origin, seq)
	}
	f.run()
	f.assert(Baseline, 0, "", doctor.StatusOK)
	f.writer.step = fsutil.WriteFileSync
	f.set(2, 2)

	rows := make(chan doctor.Result, 1)
	deliver := f.runner.cfg.Deliver
	f.runner.cfg.Deliver = func(ctx context.Context, current func() doctor.Result) {
		deliver(ctx, func() doctor.Result {
			row := current()
			rows <- row
			return row
		})
	}
	f.run()
	f.assert(New, 1, "state_unwritten", doctor.StatusWarn)
	select {
	case row := <-rows:
		if row.Status != doctor.StatusWarn || row.Fields["state"] != string(New) || row.AlertEpoch() != 1 {
			t.Fatalf("worker row = %+v", row)
		}
	case <-time.After(time.Second):
		t.Fatal("delivery worker did not sample the warning")
	}
	f.runner.waitForDelivery()
	f.posts(f.hook, warnPost)
	f.writer.step = ""
	if _, err := f.runner.Ack(siteA, point(2)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.run()
		f.assert(Acked, 1, "", doctor.StatusOK)
	}
	if latestCalls.Load() != 4 || historyCalls.Load() != 1 {
		t.Fatalf("latest calls = %d, history calls = %d", latestCalls.Load(), historyCalls.Load())
	}
}

func TestWatchWarningSurvivesLatestFailure(t *testing.T) {
	for _, mode := range []string{"hung", "not_tracked"} {
		t.Run(mode, func(t *testing.T) {
			f := newRunnerFixture(t, true)
			f.runner.cfg.Interval = 80 * time.Millisecond
			deliver := f.runner.cfg.Deliver
			evaluate := func() { deliver(t.Context(), f.row) }
			f.run()
			f.set(2, 0)
			f.run()
			evaluate()
			f.posts(f.hook, warnPost)

			f.set(3, 0)
			f.run()
			f.assert(New, 2, "", doctor.StatusWarn)
			evaluate()
			f.posts(f.hook)

			release := make(chan struct{})
			defer close(release)
			var calls atomic.Int32
			f.runner.cfg.Resolve = func(context.Context, string, int) (content.VersionLocation, error) {
				calls.Add(1)
				if mode == "hung" {
					<-release
				}
				return content.VersionLocation{}, content.ErrNotTracked
			}
			for range 2 {
				f.run()
				f.assert(New, 2, "", doctor.StatusWarn)
				evaluate()
				f.posts(f.hook)
			}
			wantCalls := int32(2)
			if mode == "hung" {
				wantCalls = 1
			}
			if calls.Load() != wantCalls {
				t.Fatalf("latest calls = %d, want %d", calls.Load(), wantCalls)
			}
			f.now = f.now.Add(opsalert.AlertMinInterval)
			evaluate()
			f.posts(f.hook, warnPost)
			if status, epoch, ok := f.runner.Delivered(VersionID, doctor.AlertKey("site", siteA)); !ok || status != doctor.StatusWarn || epoch != 2 {
				t.Fatalf("delivery = %s/%d/%t, want warn for epoch 2", status, epoch, ok)
			}
		})
	}
}

func TestWatchLatestSitesAreIsolated(t *testing.T) {
	f := setup(t, false)
	const siteC = "gamma.example"
	origins := []string{point(100), point(200), point(300)}
	f.cfg.Sites[siteB] = SiteConfig{Origin: origins[1]}
	f.cfg.Sites[siteC] = SiteConfig{Origin: origins[2]}
	release := make(chan struct{})
	defer close(release)
	var live, peak, stuckCalls, historyCalls atomic.Int32
	makeLatest := func(n, seq int) content.VersionLocation {
		return content.VersionLocation{ContentOutpoint: point(n), Seq: seq}
	}
	type latestPass struct {
		number      int
		slow, later chan struct{}
	}
	var currentPass atomic.Pointer[latestPass]
	r := NewRunner(f.open(), RunnerConfig{Interval: 150 * time.Millisecond,
		Resolve: func(ctx context.Context, origin string, seq int) (content.VersionLocation, error) {
			current := live.Add(1)
			// Each competing call also records its count, so peak cannot decrease.
			for high := peak.Load(); current > high && !peak.CompareAndSwap(high, current); high = peak.Load() {
			}
			defer live.Add(-1)

			if seq >= 0 {
				historyCalls.Add(1)
				<-release
				return makeLatest(99, seq), nil
			}
			pass := currentPass.Load()
			switch origin {
			case origins[0]:
				if pass == nil {
					return makeLatest(10, 0), nil
				}
				stuckCalls.Add(1)
				<-release
				return makeLatest(11, 1), nil
			case origins[1]:
				if pass != nil {
					close(pass.slow)
					select {
					case <-pass.later:
					case <-ctx.Done():
						return content.VersionLocation{}, ctx.Err()
					}
					return makeLatest(20+pass.number, 1), nil
				}
				return makeLatest(20, 0), nil
			default:
				if pass != nil {
					select {
					case <-pass.slow:
					case <-ctx.Done():
						return content.VersionLocation{}, ctx.Err()
					}
					close(pass.later)
					return makeLatest(30+pass.number, 0), nil
				}
				return makeLatest(30, 0), nil
			}
		}})
	r.Pass(t.Context())
	for pass := 1; pass <= 3; pass++ {
		currentPass.Store(&latestPass{number: pass, slow: make(chan struct{}), later: make(chan struct{})})
		r.Pass(t.Context())
		rows := r.DoctorResults()
		for _, row := range rows[1:] {
			if row.Status != doctor.StatusWarn || row.AlertEpoch() != uint64(pass) {
				t.Errorf("pass %d starved a healthy site: %+v", pass, row)
			}
		}
		if first := rows[0]; first.Status != doctor.StatusSkipped || first.Code != "tracker_error" {
			t.Errorf("pass %d settled stuck row = %+v", pass, first)
		}
	}
	if stuckCalls.Load() != 1 || historyCalls.Load() != 1 || peak.Load() > int32(len(origins)+1) {
		t.Fatalf("stuck latest = %d, history = %d, peak calls = %d, bound = %d",
			stuckCalls.Load(), historyCalls.Load(), peak.Load(), len(origins)+1)
	}
}

func TestWatchSkippedLatestKeepsDeliveredSubject(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		err        error
	}{
		{"error", "tracker_error", errors.New("unavailable")},
		{"not_tracked", "not_tracked", content.ErrNotTracked},
		{"deadline", "tracker_error", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunnerFixture(t, true)
			evaluate := func() { f.runner.cfg.Deliver(t.Context(), f.row) }
			f.run()
			f.set(2, 0)
			f.run()
			warning := f.row()
			evaluate()
			f.posts(f.hook, warnPost)
			f.set(3, 0)
			f.run()
			f.assert(New, 2, "", doctor.StatusWarn)
			if _, err := f.runner.Ack(siteA, point(3)); err != nil {
				t.Fatal(err)
			}

			// Reopen to prove timer recovery sees the durable earlier WARN.
			f.reopen()
			key, _ := warning.Fields["alert_key"].(string)
			if status, epoch, ok := f.runner.Delivered(warning.ID, key); !ok || status != doctor.StatusWarn || epoch != 1 {
				t.Fatalf("durable warning = %s/%d/%t", status, epoch, ok)
			}
			f.runner.cfg.Resolve = func(context.Context, string, int) (content.VersionLocation, error) {
				return content.VersionLocation{}, tc.err
			}
			f.run()
			row := f.row()
			if row.Status != doctor.StatusSkipped || string(row.Code) != tc.code || row.ID != warning.ID ||
				row.Fields["alert_key"] != key || row.AlertEpoch() != 2 {
				t.Fatalf("skipped row lost the tracker code or subject: %+v", row)
			}
			f.timer()
			restarted := NewRunner(f.open(), RunnerConfig{}).DoctorResults()[0]
			if restarted.Status != doctor.StatusOK || restarted.AlertEpoch() != 2 {
				t.Fatalf("before the first read after restart, row = %+v", restarted)
			}

			f.runner.cfg.Resolve = f.resolve
			f.run()
			f.assert(Acked, 2, "", doctor.StatusOK)
			f.timer(VersionID + "/ok")
		})
	}
}

func TestWatchSiteConfigOnlyVersionChange(t *testing.T) {
	f := newRunnerFixture(t, false)
	// The tracker sees a replacement site map with the same page outpoint
	// and a different config outpoint. The served content outpoint changes.
	siteMaps := map[string]map[string]string{
		point(1): {"index.html": point(10), "_anvil/site.json": point(11)},
		point(2): {"index.html": point(10), "_anvil/site.json": point(12)},
	}
	f.runner = NewRunner(f.open(), RunnerConfig{Resolve: func(ctx context.Context, origin string, seq int) (content.VersionLocation, error) {
		location, err := f.resolve(ctx, origin, seq)
		if _, ok := siteMaps[location.ContentOutpoint]; seq == -1 && !ok {
			t.Errorf("no site map for latest content")
		}
		return location, err
	}})
	f.run()
	assertVersion(t, f.runner.Store, siteA, Baseline, 0, "")
	f.set(2, 1)
	f.run()
	f.assert(New, 1, "", doctor.StatusWarn)
}
