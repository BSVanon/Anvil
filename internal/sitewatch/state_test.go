package sitewatch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
)

const (
	siteA = "alpha.example"
	siteB = "beta.example"
	hold  = 24 * time.Hour
)

func point(n int) string { return fmt.Sprintf("%064x_0", n) }

type fakeTracker map[string]Latest

func (f fakeTracker) Latest(origin string) Latest { return f[origin] }

type trackerResolver interface {
	Latest(origin string) Latest
}

func observeLatest(s *Store, tracker trackerResolver, name, origin string) error {
	return s.Observe(name, tracker.Latest(origin))
}

type fakeWriter struct {
	step   fsutil.WriteStep
	before func()
	calls  int
}

func (f *fakeWriter) write(path string, data []byte, opts fsutil.WriteOptions) error {
	f.calls++
	if f.before != nil {
		f.before()
	}
	opts.Before = func(step fsutil.WriteStep) error {
		if step == f.step {
			return syscall.ENOSPC
		}
		return nil
	}
	return fsutil.WriteFileAtomic(path, data, opts)
}

type fixture struct {
	t       *testing.T
	dir     string
	now     time.Time
	cfg     Config
	writer  fakeWriter
	tracker fakeTracker
}

func setup(t *testing.T, alerting bool) *fixture {
	t.Helper()
	f := &fixture{t: t, dir: t.TempDir(), now: time.Unix(1_800_000_000, 0),
		tracker: fakeTracker{point(100): {Outpoint: point(1), Seq: 0}}}
	f.cfg = Config{Sites: map[string]SiteConfig{siteA: {Origin: point(100)}},
		Hold: hold, Alerting: alerting, Now: func() time.Time { return f.now }, Write: f.writer.write}
	return f
}

func (f *fixture) open() *Store {
	f.t.Helper()
	s, err := Open(f.dir, f.cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) latest(name string, n int) {
	origin := f.cfg.Sites[name].Origin
	f.tracker[origin] = Latest{Outpoint: point(n), Seq: n - 1}
}

func (f *fixture) observe(s *Store, name string) error {
	f.t.Helper()
	return observeLatest(s, f.tracker, name, f.cfg.Sites[name].Origin)
}

func (f *fixture) pass(s *Store, names ...string) {
	f.t.Helper()
	if err := s.Retry(); err != nil {
		f.t.Fatal(err)
	}
	for _, name := range names {
		if err := f.observe(s, name); err != nil {
			f.t.Fatal(err)
		}
	}
}

func assertVersion(t *testing.T, s *Store, name string, state VersionState, epoch uint64, code doctor.Code) Version {
	t.Helper()
	for _, v := range s.Snapshot() {
		if v.Name == name {
			if v.State != state || v.Epoch != epoch || v.Code != code {
				t.Fatalf("status = %s/%d/%s, want %s/%d/%s", v.State, v.Epoch, v.Code, state, epoch, code)
			}
			return v
		}
	}
	t.Fatal("missing version")
	return Version{}
}

func TestWatchStateRestartAndOrigin(t *testing.T) {
	f := setup(t, true)
	f.cfg.Sites[siteB] = SiteConfig{Origin: point(200)}
	f.latest(siteB, 20)
	s := f.open()
	f.pass(s, siteA, siteB)
	v := assertVersion(t, s, siteA, Baseline, 0, "")
	if v.Acked != point(1) || v.AlertKey != "" {
		t.Fatal("initial version must be settled without a delivery")
	}
	info, err := os.Stat(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %o", info.Mode().Perm())
	}
	f.latest(siteA, 2)
	f.pass(s, siteA)
	s = f.open()
	assertVersion(t, s, siteA, New, 1, "")
	if result, err := s.Ack(siteA, point(2)); err != nil || !result.Durable {
		t.Fatalf("ack = %+v, %v", result, err)
	}
	s = f.open()
	assertVersion(t, s, siteA, Acked, 1, "")
	f.latest(siteA, 3)
	f.pass(s, siteA)
	assertVersion(t, s, siteA, New, 2, "")
	if err := s.MarkDelivered(VersionID, doctor.AlertKey("site", siteA), doctor.StatusWarn, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDelivered(VersionID, doctor.AlertKey("site", siteB), doctor.StatusOK, 0); err != nil {
		t.Fatal(err)
	}
	f.cfg.Sites[siteA] = SiteConfig{Origin: point(101)}
	delete(f.cfg.Sites, siteB)
	f.latest(siteA, 4)
	s = f.open()
	f.pass(s, siteA)
	v = assertVersion(t, s, siteA, Baseline, 0, "")
	if v.Acked != point(4) || v.AlertKey != "" || len(s.Snapshot()) != 1 || len(s.DeliveryReceipts("")) != 0 {
		t.Fatal("origin change or site removal retained old state")
	}
}

func TestWatchCorruptRestartsWarnUntilAcknowledged(t *testing.T) {
	f := setup(t, false)
	f.cfg.Sites[siteB] = SiteConfig{Origin: point(200)}
	f.latest(siteB, 20)
	path := filepath.Join(f.dir, "sitewatch", "state.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.open()
	if data, err := os.ReadFile(path + ".corrupt"); string(data) != "broken" || err != nil {
		t.Fatalf("corrupt copy: %q, %v", data, err)
	}
	s := f.open() // Restart after quarantine, before the reset can be saved.
	epoch := uint64(f.now.Unix())
	f.pass(s, siteA, siteB)
	assertVersion(t, s, siteA, Reset, epoch, "")
	assertVersion(t, s, siteB, Reset, epoch, "")
	f.now = f.now.Add(2 * hold)
	s = f.open()
	f.pass(s, siteA, siteB)
	assertVersion(t, s, siteA, Reset, epoch, "")
	if _, err := s.Ack(siteA, point(1)); err != nil {
		t.Fatal(err)
	}
	assertVersion(t, s, siteA, Acked, epoch, "")
	assertVersion(t, s, siteB, Reset, epoch, "")
}

func TestWatchUnackedBoundAndSnapshotIsolation(t *testing.T) {
	f := setup(t, true)
	s := f.open()
	f.pass(s, siteA)
	var want []string
	for n := 2; n <= 20; n++ {
		f.latest(siteA, n)
		f.pass(s, siteA)
		if n <= 16 {
			want = append(want, point(n))
		}
	}
	want = append(want, point(20))
	v := assertVersion(t, s, siteA, New, 19, "")
	if !slices.Equal(v.Unacked, want) {
		t.Fatalf("unacked: %v", v.Unacked)
	}
	v.Unacked[0] = "changed"
	view := s.Snapshot()
	view[0].Name = "changed"
	if v := assertVersion(t, s, siteA, New, 19, ""); !slices.Equal(v.Unacked, want) {
		t.Fatal("snapshot shared mutable storage")
	}
	if err := s.Observe(siteA, Latest{Unavailable: "not_tracked"}); err != nil {
		t.Fatal(err)
	}
	assertVersion(t, s, siteA, Unavailable, 19, "not_tracked")
	f.tracker[point(100)] = Latest{Outpoint: point(20), Seq: 99}
	f.pass(s, siteA)
	if v := assertVersion(t, s, siteA, New, 19, ""); v.Seq != 99 {
		t.Fatal("same content at a different sequence must update only the sequence")
	}
	f.latest(siteA, 2)
	f.pass(s, siteA)
	assertVersion(t, s, siteA, New, 20, "")
}

func TestWatchWriteFailureAndRetry(t *testing.T) {
	for _, step := range []fsutil.WriteStep{fsutil.WriteTempWrite, fsutil.WriteFileSync, fsutil.WriteRename} {
		t.Run(string(step), func(t *testing.T) {
			f := setup(t, true)
			s := f.open()
			f.pass(s, siteA)
			f.latest(siteA, 2)
			f.writer.step = step
			f.writer.before = func() {
				assertVersion(t, s, siteA, New, 1, "state_unwritten")
			}
			if err := f.observe(s, siteA); !errors.Is(err, ErrWatchState) {
				t.Fatalf("observe error = %v", err)
			}
			assertVersion(t, s, siteA, New, 1, "state_unwritten")
			assertVersion(t, f.open(), siteA, Baseline, 0, "")
			f.writer.step, f.writer.before = "", nil
			f.pass(s, siteA)
			assertVersion(t, f.open(), siteA, New, 1, "")
		})
	}
}

func TestWatchAckUncertainAndFailed(t *testing.T) {
	f := setup(t, true)
	s := f.open()
	f.pass(s, siteA)
	f.latest(siteA, 2)
	f.pass(s, siteA)
	before := s.Snapshot()
	f.writer.step = fsutil.WriteRename
	f.writer.before = func() {
		if !reflect.DeepEqual(s.Snapshot(), before) {
			t.Fatal("ack applied before persistence")
		}
	}
	if _, err := s.Ack(siteA, point(2)); !errors.Is(err, ErrWatchState) || !reflect.DeepEqual(s.Snapshot(), before) {
		t.Fatalf("failed ack changed state or error = %v", err)
	}
	f.writer.step = fsutil.WriteDirSync
	result, err := s.Ack(siteA, point(2))
	if err != nil || !result.Acked || result.Durable || result.Already {
		t.Fatalf("uncertain ack = %+v, %v", result, err)
	}
	assertVersion(t, s, siteA, Acked, 1, "state_unsure")
	assertVersion(t, f.open(), siteA, Acked, 1, "")
	f.writer.step, f.writer.before = "", nil
	f.pass(s, siteA)
	assertVersion(t, s, siteA, Acked, 1, "")
}

func TestWatchUnwrittenBaselineAck(t *testing.T) {
	f := setup(t, true)
	s := f.open()
	f.writer.step = fsutil.WriteTempWrite
	if err := f.observe(s, siteA); !errors.Is(err, ErrWatchState) {
		t.Fatalf("baseline write = %v", err)
	}
	if _, err := s.Ack(siteA, point(1)); !errors.Is(err, ErrWatchState) {
		t.Fatalf("ack of unwritten baseline = %v", err)
	}
	f.writer.step = ""
	result, err := s.Ack(siteA, point(1))
	if err != nil || !result.Durable {
		t.Fatalf("ack = %+v, %v", result, err)
	}
	assertVersion(t, f.open(), siteA, Baseline, 0, "")
}

func TestWatchConcurrentAckAndObserve(t *testing.T) {
	f := setup(t, true)
	f.cfg.Sites[siteB] = SiteConfig{Origin: point(200)}
	f.latest(siteB, 20)
	s := f.open()
	f.pass(s, siteA, siteB)
	f.latest(siteA, 2)
	f.pass(s, siteA)
	f.latest(siteA, 3)
	f.latest(siteB, 21)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var result AckResult
	var ackErr, observeErr error
	wg.Go(func() { <-start; result, ackErr = s.Ack(siteA, point(2)) })
	wg.Go(func() { <-start; observeErr = f.observe(s, siteA) })
	close(start)
	wg.Wait()
	if observeErr != nil {
		t.Fatal(observeErr)
	}
	f.pass(s, siteB)
	v := assertVersion(t, f.open(), siteA, New, 2, "")
	switch {
	case errors.Is(ackErr, ErrWatchAckStale):
		if v.Acked != point(1) {
			t.Fatal("stale acknowledgement changed the version")
		}
	case ackErr == nil && result.Acked && result.Durable:
		if v.Acked != point(2) {
			t.Fatal("successful acknowledgement must apply only to the older version")
		}
	default:
		t.Fatalf("unexpected acknowledgement: %+v, %v", result, ackErr)
	}
	assertVersion(t, s, siteB, New, 1, "")
	f.latest(siteA, 4)
	f.latest(siteB, 22)
	f.pass(s, siteA, siteB)
	reopened := f.open()
	assertVersion(t, reopened, siteA, New, 3, "")
	assertVersion(t, reopened, siteB, New, 2, "")
	if _, err := s.Ack("missing.example", point(2)); !errors.Is(err, ErrWatchUnknown) {
		t.Fatalf("unknown site error = %v", err)
	}
}
