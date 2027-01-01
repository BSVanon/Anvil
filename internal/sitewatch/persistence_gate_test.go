package sitewatch

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/fsutil"
)

func TestWatchOversizedStateQuarantined(t *testing.T) {
	f := setup(t, false)
	s := f.open()
	f.pass(s, siteA)
	path := filepath.Join(f.dir, "sitewatch", "state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Legal JSON whitespace ensures the result depends on the byte bound.
	raw = append(raw, bytes.Repeat([]byte(" "), 1<<20)...)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	assertVersion(t, f.open(), siteA, Reset, uint64(f.now.Unix()), "state_unwritten")
	if info, err := os.Stat(path + ".corrupt"); err != nil || info.Size() != int64(len(raw)) {
		t.Fatalf("quarantine stat = %v, %v", info, err)
	}
}

func TestWatchMarkDeliveredDuringAckSync(t *testing.T) {
	f := setup(t, true)
	const siteB = "second.example"
	f.cfg.Sites[siteB] = SiteConfig{Origin: point(200)}
	f.latest(siteB, 3)
	entered, release := make(chan struct{}), make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	block := false
	f.cfg.Write = func(path string, data []byte, opts fsutil.WriteOptions) error {
		opts.Before = func(step fsutil.WriteStep) error {
			if block && step == fsutil.WriteFileSync {
				close(entered)
				<-release
				block = false
			}
			return nil
		}
		return fsutil.WriteFileAtomic(path, data, opts)
	}
	s := f.open()
	f.pass(s, siteA, siteB)
	f.latest(siteA, 2)
	f.latest(siteB, 4)
	f.pass(s, siteA, siteB)
	block = true
	acked := make(chan error, 1)
	go func() {
		_, err := s.Ack(siteA, point(2))
		acked <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("ack did not reach fsync")
	}
	key := doctor.AlertKey("site", siteB)
	marked := make(chan error, 1)
	go func() { marked <- s.MarkDelivered(VersionID, key, doctor.StatusWarn, 1) }()
	select {
	case err := <-marked:
		if err != nil && !errors.Is(err, ErrWatchState) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("site B could not record a delivery while A was syncing")
	}
	assertVersion(t, s, siteB, New, 1, "delivery_unwritten")
	close(release)
	released = true
	if err := <-acked; err != nil {
		t.Fatal(err)
	}
	assertVersion(t, s, siteA, Acked, 1, "")
	if err := s.Retry(); err != nil {
		t.Fatal(err)
	}
	if status, epoch, ok := f.open().Delivered(VersionID, key); !ok || status != doctor.StatusWarn || epoch != 1 {
		t.Fatalf("reopened receipt = %s/%d/%t", status, epoch, ok)
	}
}
