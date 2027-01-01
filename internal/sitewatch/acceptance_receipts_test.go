package sitewatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

const configFailPost = doctor.WatchSiteConfigID + "/fail"

type watchPostCapture chan string

func (posts watchPostCapture) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	var body struct{ Row, Status string }
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	posts <- body.Row + "/" + body.Status
	return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
}

type watchAcceptance struct {
	*runnerFixture
	unreadable bool
}

func newWatchAcceptance(t *testing.T) *watchAcceptance {
	t.Helper()
	posts := make(watchPostCapture, 32)
	netguard.SetRoundTripperForTest(t, posts)
	f := &watchAcceptance{runnerFixture: &runnerFixture{
		fixture: setup(t, true), history: make(map[int]string),
		hook: webhook{url: "https://hook.example/", posts: posts},
	}}
	site := f.cfg.Sites[siteA]
	site.Subjects = []Subject{{ID: doctor.WatchSiteConfigID, Key: doctor.AlertKey("site", siteA)}}
	f.cfg.Sites[siteA] = site
	f.set(1, 0)
	f.reopen()
	return f
}

func (f *watchAcceptance) notifier(report opsalert.Report) *opsalert.Notifier {
	return opsalert.New(opsalert.Config{WebhookURL: f.hook.url, EvalInterval: time.Millisecond}, report,
		opsalert.WithDeliveryStore(f.runner.Store), opsalert.WithClock(f.cfg.Now), opsalert.WithLogf(func(string, ...any) {}))
}

func (f *watchAcceptance) reopen() {
	f.runner = NewRunner(f.open(), RunnerConfig{Resolve: f.resolve, ReadContent: f.read,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	f.runner.cfg.Deliver = f.notifier(nil).EvaluateCurrent
}

func (f *watchAcceptance) read(_ context.Context, outpoint string) ([]byte, string, error) {
	switch outpoint {
	case point(1):
		if f.unreadable {
			return nil, "", errors.New("unavailable")
		}
		return []byte("healthy"), "text/html", nil
	case point(2), point(3):
		return fmt.Appendf(nil, `{"_anvil/site.json":%q}`, point(99)), "ord-fs/json", nil
	case point(99):
		return []byte(`{"v":1,"headers":{"cOnTeNt-SeCuRiTy-PoLiCy":"\nbad"}}`), "text/plain", nil
	default:
		return nil, "", errors.New("unexpected content")
	}
}

func (f *watchAcceptance) configRow(code string, epoch uint64, seq int) doctor.Result {
	f.t.Helper()
	rows := f.runner.DoctorResults()
	if len(rows) != 2 {
		f.t.Fatalf("watch rows = %+v, want version and config", rows)
	}
	want := doctor.WatchSiteConfig(siteA, doctor.Code(code), epoch, seq)
	if !reflect.DeepEqual(rows[1], want) {
		f.t.Fatalf("config row = %+v, want %+v", rows[1], want)
	}
	return rows[1]
}

func requireWatchReceipt(t *testing.T, s *Store, id string, status doctor.Status, epoch uint64, present bool) {
	t.Helper()
	got, at, ok := s.Delivered(id, doctor.AlertKey("site", siteA))
	if ok != present || (ok && (got != status || at != epoch)) {
		t.Fatalf("%s receipt = %s/%d/%t, want %s/%d/%t", id, got, at, ok, status, epoch, present)
	}
}

func TestWatchAcceptanceCrashReceiptMatrix(t *testing.T) {
	for _, tc := range []struct {
		name            string
		version, config bool
	}{
		{name: "neither"}, {name: "version", version: true},
		{name: "config", config: true}, {name: "both", version: true, config: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchAcceptance(t)
			f.run()
			f.set(2, 1)
			f.run()
			version := f.row()
			config := f.configRow("header_dropped", 1, 1)
			assertVersion(t, f.open(), siteA, New, 1, "")
			n := f.notifier(nil)
			post := func(row doctor.Result, durable bool, want string) {
				t.Helper()
				f.writer.step = ""
				if !durable {
					f.writer.step = fsutil.WriteFileSync
				}
				n.EvaluateNow(t.Context(), row)
				f.posts(f.hook, want)
			}
			// When only config survives, write it first so the later failed
			// atomic write cannot make the missing version receipt durable.
			if tc.config && !tc.version {
				post(config, true, configFailPost)
				post(version, false, warnPost)
			} else {
				post(version, tc.version, warnPost)
				post(config, tc.config, configFailPost)
			}

			f.writer.step = ""
			f.reopen()
			f.assert(New, 1, "", doctor.StatusWarn)
			requireWatchReceipt(t, f.runner.Store, VersionID, doctor.StatusWarn, 1, tc.version)
			requireWatchReceipt(t, f.runner.Store, doctor.WatchSiteConfigID, doctor.StatusFail, 1, tc.config)
			f.run()
			f.configRow("header_dropped", 1, 1)
			var want []string
			if !tc.config {
				want = append(want, configFailPost)
			}
			if !tc.version {
				want = append(want, warnPost)
			}
			f.timer(want...)
			requireWatchReceipt(t, f.runner.Store, VersionID, doctor.StatusWarn, 1, true)
			requireWatchReceipt(t, f.runner.Store, doctor.WatchSiteConfigID, doctor.StatusFail, 1, true)
			f.now = f.now.Add(opsalert.AlertMinInterval)
			f.timer()
		})
	}
}

func TestWatchAcceptanceEpochAndAck(t *testing.T) {
	f := newWatchAcceptance(t)
	f.run()
	f.configRow("none", 0, 0)
	f.timer()
	requireWatchReceipt(t, f.runner.Store, doctor.WatchSiteConfigID, "", 0, false)

	f.set(2, 1)
	f.run()
	f.configRow("header_dropped", 1, 1)
	f.timer(configFailPost, warnPost)
	f.set(3, 2)
	f.run()
	f.configRow("header_dropped", 2, 2)
	f.timer(configFailPost, warnPost)

	f.tip.Outpoint, f.tip.Seq = point(2000), 3
	f.run()
	f.configRow("header_dropped", 2, 3)
	f.timer()
	f.reopen()
	f.run()
	f.configRow("header_dropped", 2, 3)
	f.timer()

	f.set(2, 1)
	f.run()
	before := f.configRow("header_dropped", 3, 1)
	f.timer(configFailPost, warnPost)
	if ack, err := f.runner.Ack(siteA, point(2)); err != nil || !ack.Durable || !ack.Acked {
		t.Fatalf("ack = %+v, %v", ack, err)
	}
	f.assert(Acked, 3, "", doctor.StatusOK)
	if got := f.configRow("header_dropped", 3, 1); !reflect.DeepEqual(got, before) {
		t.Fatalf("ack changed config: %+v -> %+v", before, got)
	}
	f.timer(VersionID + "/ok")

	site := f.cfg.Sites[siteA]
	site.Origin = point(101)
	f.cfg.Sites[siteA] = site
	f.reopen()
	requireWatchReceipt(t, f.runner.Store, doctor.WatchSiteConfigID, "", 0, false)
	f.run()
	f.assert(Baseline, 0, "", doctor.StatusOK)
	f.configRow("header_dropped", 0, 1)
	f.timer(configFailPost)
}

func TestWatchAcceptanceConfigRetention(t *testing.T) {
	f := newWatchAcceptance(t)
	f.run()
	f.set(2, 1)
	f.run()
	f.configRow("header_dropped", 1, 1)
	f.timer(configFailPost, warnPost)
	if ack, err := f.runner.Ack(siteA, point(2)); err != nil || !ack.Durable {
		t.Fatalf("ack = %+v, %v", ack, err)
	}
	f.timer(VersionID + "/ok")
	requireWatchReceipt(t, f.runner.Store, doctor.WatchSiteConfigID, doctor.StatusFail, 1, true)

	// Force a refresh from the provider for the same tuple.
	f.runner.expected.cache.facts = factCache[contentKey, contentFact]{limit: 1}
	f.runner.cfg.ReadContent = func(context.Context, string) ([]byte, string, error) {
		return nil, "", errors.New("refresh failed")
	}
	f.run()
	f.configRow("header_dropped", 1, 1)
	f.runner.cfg.Resolve = func(context.Context, string, int) (content.VersionLocation, error) {
		return content.VersionLocation{}, content.ErrNoVersion
	}
	f.run()
	f.configRow("header_dropped", 1, 1)
	f.timer()
	f.runner.cfg.Resolve = notTracked
	f.run()
	f.configRow("not_tracked", 1, 0)
	f.timer()
	f.runner.cfg.Resolve = f.resolve
	f.set(3, 2)
	f.run()
	f.configRow("not_observed", 2, 2)
	f.timer(warnPost)
}
