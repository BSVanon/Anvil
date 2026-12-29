package sitewatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
	"github.com/BSVanon/Anvil/internal/opsalert"
)

type webhook struct {
	url   string
	posts chan string
}

func newWebhook(t *testing.T, status int) webhook {
	t.Helper()
	posts := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Row, Status string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		posts <- body.Row + "/" + body.Status
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return webhook{url: server.URL + "/private-webhook", posts: posts}
}

func (w webhook) pass(f *fixture, s *Store, delivery opsalert.DeliveryStore, want ...string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var logs strings.Builder
	madeReport := false
	n := opsalert.New(opsalert.Config{WebhookURL: w.url, EvalInterval: time.Millisecond},
		func(context.Context) []doctor.Result {
			if madeReport {
				cancel()
				return nil
			}
			madeReport = true
			return versionRows(s)
		}, opsalert.WithDeliveryStore(delivery), opsalert.WithClock(f.cfg.Now),
		opsalert.WithLogf(func(format string, args ...any) {
			// The format and the only dynamic code must remain fixed.
			logs.WriteString(format)
			for _, arg := range args {
				if code, ok := arg.(string); !ok || code != "status" {
					f.t.Errorf("unexpected log argument")
				}
			}
		}))
	n.Run(ctx)
	if !madeReport || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		f.t.Fatal("notifier did not complete one pass")
	}
	for _, sensitive := range []string{siteA, point(100), point(2), w.url, "/private-webhook"} {
		if strings.Contains(logs.String(), sensitive) {
			f.t.Fatal("notifier logged private watch data")
		}
	}
	var got []string
	for len(w.posts) > 0 {
		got = append(got, <-w.posts)
	}
	if !reflect.DeepEqual(got, want) {
		f.t.Fatalf("POSTs = %v, want %v", got, want)
	}
}

func versionRows(s *Store) []doctor.Result {
	var rows []doctor.Result
	for _, version := range s.Snapshot() {
		status := doctor.StatusOK
		switch version.State {
		case New, Reset:
			status = doctor.StatusWarn
		case Unavailable:
			status = doctor.StatusSkipped
		}
		rows = append(rows, doctor.Result{ID: VersionID, Status: status, Code: version.Code,
			Fields: map[string]any{"alert_key": version.AlertKey, "alert_epoch": version.Epoch}})
	}
	return rows
}

type crashBeforeMark struct{ *Store }

func (crashBeforeMark) MarkDelivered(string, string, doctor.Status, uint64) error {
	return ErrWatchState
}

const warnPost = VersionID + "/warn"

func startNew(f *fixture) *Store {
	f.t.Helper()
	s := f.open()
	f.pass(s, siteA)
	f.latest(siteA, 2)
	f.pass(s, siteA)
	return s
}

func TestWatchDeliveryRestartWindows(t *testing.T) {
	for _, window := range []string{"before_post", "before_mark", "after_delivery"} {
		t.Run(window, func(t *testing.T) {
			f := setup(t, true)
			s := startNew(f)
			hook := newWebhook(t, http.StatusNoContent)
			if window == "before_mark" {
				hook.pass(f, s, crashBeforeMark{s}, warnPost)
			}
			if window == "after_delivery" {
				hook.pass(f, s, s, warnPost)
			}
			s = f.open()
			f.pass(s, siteA)
			assertVersion(t, s, siteA, New, 1, "")
			if window == "after_delivery" {
				hook.pass(f, s, s)
			} else {
				hook.pass(f, s, s, warnPost)
			}
			s = f.open()
			hook.pass(f, s, s)
		})
	}
}

func TestWatchPersistenceOutageBeyondHold(t *testing.T) {
	for _, window := range []string{"all_writes_fail", "delivery_write_fails"} {
		t.Run(window, func(t *testing.T) {
			f := setup(t, true)
			s := f.open()
			f.pass(s, siteA)
			f.latest(siteA, 2)
			if window == "all_writes_fail" {
				f.writer.step = fsutil.WriteTempWrite
				if err := f.observe(s, siteA); !errors.Is(err, ErrWatchState) {
					t.Fatalf("observe during outage: %v", err)
				}
				assertVersion(t, s, siteA, New, 1, "state_unwritten")
			} else {
				f.pass(s, siteA)
			}
			firstSeen := f.now
			f.writer.step = fsutil.WriteTempWrite
			hook := newWebhook(t, http.StatusNoContent)
			hook.pass(f, s, s, warnPost)
			assertVersion(t, s, siteA, New, 1, "delivery_unwritten")
			if len(s.DeliveryReceipts(VersionID)) != 0 {
				t.Fatal("failed write exposed an unwritten receipt as durable")
			}
			f.now = f.now.Add(30 * time.Hour)
			if err := s.Retry(); !errors.Is(err, ErrWatchState) {
				t.Fatalf("retry during outage: %v", err)
			}
			if err := f.observe(s, siteA); !errors.Is(err, ErrWatchState) {
				t.Fatalf("in-memory expiry during outage: %v", err)
			}
			assertVersion(t, s, siteA, Expired, 1, "delivery_unwritten")
			s = f.open()
			f.writer.step = ""
			f.pass(s, siteA)
			if window == "all_writes_fail" {
				assertVersion(t, s, siteA, New, 1, "")
				if s.file.Sites[siteA].NewSince != f.now.Unix() {
					t.Fatal("lost transition did not restart hold")
				}
			} else {
				assertVersion(t, s, siteA, New, 1, "alert_undelivered")
				if s.file.Sites[siteA].NewSince != firstSeen.Unix() {
					t.Fatal("persisted transition lost its observation time")
				}
			}
			hook.pass(f, s, s, warnPost)
			if receipt := s.file.Delivered[versionSubject(siteA)]; receipt.At != f.now.Unix() {
				t.Fatal("receipt did not use delivery time")
			}
			s = f.open()
			f.now = f.now.Add(hold - time.Second)
			f.pass(s, siteA)
			assertVersion(t, s, siteA, New, 1, "")
			hook.pass(f, s, s)
			f.now = f.now.Add(time.Second)
			f.pass(s, siteA)
			assertVersion(t, s, siteA, Expired, 1, "")
		})
	}
}

func TestWatchDeliveryRetriesUnwrittenVersionInOneWrite(t *testing.T) {
	f := setup(t, true)
	s := f.open()
	f.pass(s, siteA)
	f.latest(siteA, 2)
	f.writer.step = fsutil.WriteRename
	if err := f.observe(s, siteA); !errors.Is(err, ErrWatchState) {
		t.Fatalf("unwritten observation = %v", err)
	}
	f.writer.step = ""
	before := f.writer.calls
	newWebhook(t, http.StatusNoContent).pass(f, s, s, warnPost)
	if f.writer.calls != before+1 {
		t.Fatal("delivery must retry immediately with exactly one write")
	}
	s = f.open()
	assertVersion(t, s, siteA, New, 1, "")
	if status, epoch, ok := s.Delivered(VersionID, doctor.AlertKey("site", siteA)); !ok || epoch != 1 || status != doctor.StatusWarn {
		t.Fatal("version and its receipt did not survive the same write")
	}
}

func TestWatchUnsentAndLateDelivery(t *testing.T) {
	f := setup(t, true)
	s := startNew(f)
	f.latest(siteA, 3)
	f.pass(s, siteA)
	f.latest(siteA, 4)
	f.pass(s, siteA)
	failing := newWebhook(t, http.StatusServiceUnavailable)
	failing.pass(f, s, s, warnPost)
	for i := 0; i < 2; i++ {
		f.now = f.now.Add(15 * time.Hour)
		s = f.open()
		f.pass(s, siteA)
		code := doctor.Code("")
		if i == 1 {
			code = "alert_undelivered"
		}
		assertVersion(t, s, siteA, New, 3, code)
		failing.pass(f, s, s, warnPost)
	}
	if err := s.MarkDelivered(VersionID, doctor.AlertKey("site", siteA), doctor.StatusWarn, 2); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(hold)
	f.pass(s, siteA)
	assertVersion(t, s, siteA, New, 3, "alert_undelivered")
	hook := newWebhook(t, http.StatusNoContent)
	hook.pass(f, s, s, warnPost)
	at := f.now
	f.now = at.Add(-time.Minute)
	f.pass(s, siteA)
	assertVersion(t, s, siteA, New, 3, "")
	f.now = at.Add(hold - time.Second)
	f.pass(s, siteA)
	assertVersion(t, s, siteA, New, 3, "")
	f.now = at.Add(hold)
	f.pass(s, siteA)
	assertVersion(t, s, siteA, Expired, 3, "")
}

func TestWatchNoWebhookHoldAndAckBeyondHold(t *testing.T) {
	f := setup(t, true)
	s := startNew(f)
	f.now = f.now.Add(30 * time.Hour)
	f.pass(s, siteA)
	before := s.Snapshot()
	f.writer.step = fsutil.WriteTempWrite
	if _, err := s.Ack(siteA, point(2)); !errors.Is(err, ErrWatchState) || !reflect.DeepEqual(s.Snapshot(), before) {
		t.Fatalf("ack during outage = %v", err)
	}
	assertVersion(t, s, siteA, New, 1, "alert_undelivered")
	s = f.open()
	assertVersion(t, s, siteA, New, 1, "alert_undelivered")
	f.writer.step = ""
	if _, err := s.Ack(siteA, point(2)); err != nil {
		t.Fatal(err)
	}
	s = f.open()
	result, err := s.Ack(siteA, point(2))
	if err != nil || result != (AckResult{Acked: true, Durable: true, Already: true}) {
		t.Fatalf("retried acknowledgement = %+v, %v", result, err)
	}
	assertVersion(t, s, siteA, Acked, 1, "")
	newWebhook(t, http.StatusNoContent).pass(f, s, s)

	f.cfg.Alerting = false
	s = f.open()
	f.latest(siteA, 3)
	f.pass(s, siteA)
	f.now = f.now.Add(hold - time.Second)
	f.pass(s, siteA)
	assertVersion(t, s, siteA, New, 2, "")
	f.now = f.now.Add(time.Second)
	f.pass(s, siteA)
	before = s.Snapshot()
	if v := assertVersion(t, s, siteA, Expired, 2, ""); v.Acked != point(2) {
		t.Fatal("expiry changed acked outpoint")
	}
	if _, err := s.Ack(siteA, point(2)); !errors.Is(err, ErrWatchAckStale) || !reflect.DeepEqual(s.Snapshot(), before) {
		t.Fatalf("stale acknowledgement = %v", err)
	}
	if result, err := s.Ack(siteA, point(3)); err != nil || !result.Durable || result.Already {
		t.Fatalf("acknowledging expired version = %+v, %v", result, err)
	}
	assertVersion(t, f.open(), siteA, Acked, 2, "")
}
