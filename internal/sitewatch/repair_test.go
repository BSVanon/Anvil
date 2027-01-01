package sitewatch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

func TestWatchDropsPublicationCanceledDuringAccept(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	site := newExpectedRunner([]string{siteA}).sites[siteA]
	pass := site.begin(ctx)
	original := site.value.Load()
	if publishPart(pass, historyPart, &historySet{}, false, cancel) || site.value.Load() != original {
		t.Fatal("canceled history publication became visible")
	}
	if !pass.publishGateway("test", "incomplete", true) {
		t.Fatal("owning pass could not publish final incomplete outcome")
	}
}

func TestWatchConfigWriteFailureKeepsVersionRow(t *testing.T) {
	for _, step := range []fsutil.WriteStep{fsutil.WriteFileSync, fsutil.WriteDirSync} {
		t.Run(string(step), func(t *testing.T) {
			f := newWatchAcceptance(t)
			f.run()
			f.writer.step = step
			key := doctor.AlertKey("site", siteA)
			if err := f.runner.MarkDelivered(doctor.WatchSiteConfigID, key, doctor.StatusFail, 0); !errors.Is(err, ErrWatchState) {
				t.Fatalf("config receipt write error = %v", err)
			}
			f.assert(Baseline, 0, "", doctor.StatusOK)
		})
	}
}

func TestWatchRepeatedAckUsesVersionDurability(t *testing.T) {
	t.Run("config-receipt", func(t *testing.T) {
		f := newWatchAcceptance(t)
		f.run()
		key := doctor.AlertKey("site", siteA)
		want := AckResult{Acked: true, Durable: true, Already: true}
		if got, err := f.runner.Ack(siteA, point(1)); err != nil || got != want {
			t.Fatalf("baseline Ack = %+v, %v, want %+v", got, err, want)
		}
		f.writer.step = fsutil.WriteDirSync
		if err := f.runner.MarkDelivered(doctor.WatchSiteConfigID, key, doctor.StatusFail, 0); !errors.Is(err, ErrWatchState) {
			t.Fatalf("config receipt write error = %v", err)
		}
		if got, err := f.runner.Ack(siteA, point(1)); err != nil || got != want {
			t.Fatalf("Ack after uncertain config receipt = %+v, %v, want %+v", got, err, want)
		}
	})
	t.Run("version-state", func(t *testing.T) {
		f := setup(t, false)
		s := f.open()
		f.pass(s, siteA)
		f.latest(siteA, 2)
		f.pass(s, siteA)
		f.writer.step = fsutil.WriteDirSync
		if got, err := s.Ack(siteA, point(2)); err != nil || got != (AckResult{Acked: true}) {
			t.Fatalf("initial uncertain Ack = %+v, %v", got, err)
		}
		want := AckResult{Acked: true, Already: true}
		if got, err := s.Ack(siteA, point(2)); err != nil || got != want {
			t.Fatalf("repeated uncertain Ack = %+v, %v, want %+v", got, err, want)
		}
	})
}

func TestWatchHealthyVersionWritesStayInObservationOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, true)
		aOrigin, bOrigin := f.cfg.Sites[siteA].Origin, point(200)
		f.cfg.Sites[siteB] = SiteConfig{Origin: bOrigin}
		f.latest(siteB, 3)
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		var block bool
		f.cfg.Write = func(path string, data []byte, opts fsutil.WriteOptions) error {
			if block {
				block = false
				close(entered)
				<-release
			}
			return fsutil.WriteFileAtomic(path, data, opts)
		}
		s := f.open()
		f.pass(s, siteA, siteB)
		posts := make(watchPostCapture, 4)
		netguard.SetRoundTripperForTest(t, posts)
		notifier := opsalert.New(opsalert.Config{WebhookURL: "https://hook.example/"}, nil,
			opsalert.WithDeliveryStore(s), opsalert.WithClock(f.cfg.Now))
		var immediate []doctor.Result
		contentRelease := make(chan struct{})
		var finishContent sync.Once
		done := make(chan struct{})
		defer func() {
			unblock()
			finishContent.Do(func() { close(contentRelease) })
			<-done
		}()
		r := NewRunner(s, RunnerConfig{
			Resolve: func(_ context.Context, origin string, _ int) (content.VersionLocation, error) {
				if origin == aOrigin {
					return content.VersionLocation{Outpoint: point(2), ContentOutpoint: point(2)}, nil
				}
				<-entered
				return content.VersionLocation{Outpoint: point(4), ContentOutpoint: point(4)}, nil
			},
			ReadContent: func(_ context.Context, outpoint string) ([]byte, string, error) {
				if outpoint == point(2) {
					<-contentRelease
				}
				return nil, "text/plain", nil
			},
			Deliver: func(ctx context.Context, current func() doctor.Result) {
				row := current()
				immediate = append(immediate, row)
				notifier.EvaluateNow(ctx, row)
			},
		})
		block = true
		go func() {
			r.Pass(t.Context())
			r.waitForDelivery()
			close(done)
		}()
		<-entered
		synctest.Wait()
		assertVersion(t, s, siteB, Baseline, 0, "")
		unblock()
		synctest.Wait()
		assertVersion(t, s, siteB, New, 1, "")
		if len(immediate) != 0 {
			t.Errorf("healthy writes went through the unwritten worker: %+v", immediate)
		}
		// The normal notifier can post B even while A's expected read is pinned.
		notifier.EvaluateNow(t.Context(), r.DoctorResults()[1])
		select {
		case got := <-posts:
			if got != warnPost {
				t.Fatalf("B posted %q, want %q", got, warnPost)
			}
		default:
			t.Fatal("B did not post")
		}
	})
}

func TestWatchOversizeBodiesChargeAtMostReservations(t *testing.T) {
	e := newExpectedRunner([]string{"a", "b", "c"})
	p := &expectedPass{budget: &e.bytes}
	raw := make([]byte, 90<<20)
	read := func(context.Context, string) ([]byte, string, error) { return raw, "ord-fs/json", nil }
	for name, site := range e.sites {
		w := expectedWork{pass: p, site: site.begin(t.Context())}
		fact, ok := w.fact(&e.cache, contentKey{outpoint: name}, read)
		if !ok || !fact.siteMap.Present || fact.siteMap.Valid {
			t.Fatalf("oversize map %q was not refused", name)
		}
	}
	if p.spent > passBytes || p.spent != 3*gateway.SiteMapMaxBytes || e.bytes.outstanding != 0 {
		t.Fatalf("spent = %d, outstanding = %d", p.spent, e.bytes.outstanding)
	}
}
