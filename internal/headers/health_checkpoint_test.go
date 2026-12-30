package headers

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/libsv/go-p2p/wire"
)

// syncBuffer is a log destination safe to read while a logger writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// captureLog sends the default slog logger, which the store logs to, to a
// buffer for the rest of the test.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

const (
	logCheckpointMismatch   = "disagrees with the checkpoint"
	logCheckpointUnreadable = "cannot read its block at the checkpoint height"
)

// TestCheckpointMismatchIsReportedNotFrozen (probe A of the review): a store
// whose block at the checkpoint height is another block is reported as a
// mismatch when it opens and on every CheckpointStatus call, is logged at
// ERROR once, and still extends its chain. The checkpoint never freezes a
// stored chain; the remedy is a header rebuild.
func TestCheckpointMismatchIsReportedNotFrozen(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)
	logs := captureLog(t)
	branch := relinked(c.at(cp-1).BlockHash(), c.span(cp, 976301), 0x01)
	seed := append(append([]*wire.BlockHeader{}, c.span(c.first, cp-1)...), branch[:len(branch)-1]...)
	s := openSeededStore(t, hashSkipStore, c.first, seed)
	if s.Tip() != 976300 {
		t.Fatalf("tip %d, want 976300", s.Tip())
	}
	if got := strings.Count(logs.String(), logCheckpointMismatch); got != 1 {
		t.Fatalf("opening the store logged the mismatch %d times, want 1:\n%s", got, logs)
	}
	stored := branch[0].BlockHash().String()
	for i := 0; i < 3; i++ {
		st := s.CheckpointStatus()
		if st.State != CheckpointMismatch || st.OK == nil || *st.OK || st.Height != cp ||
			st.Hash != mainnetCheckpointHash || st.StoredHash != stored || st.Error != "" {
			t.Fatalf("status %+v, want a mismatch naming the stored block %s", st, stored)
		}
	}
	if err := s.AddHeaders(976301, branch[len(branch)-1:]); err != nil {
		t.Fatalf("a store on another chain must keep extending it: %v", err)
	}
	if s.Tip() != 976301 {
		t.Fatalf("tip %d, want 976301", s.Tip())
	}
	if st := s.CheckpointStatus(); st.State != CheckpointMismatch {
		t.Fatalf("status %+v after a new header, want the mismatch still reported", st)
	}
	if got := strings.Count(logs.String(), logCheckpointMismatch); got != 1 {
		t.Fatalf("the mismatch was logged %d times after more status calls and a new header, want once:\n%s", got, logs)
	}
}

// readErrorNamingAFile returns a real file-system read error, whose text
// names a file and its path, and that file name.
func readErrorNamingAFile(t *testing.T) (error, string) {
	t.Helper()
	const name = "000123.ldb"
	_, err := os.Open(filepath.Join(t.TempDir(), "headers", name))
	if err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("want a read error naming %s, got %v", name, err)
	}
	return err, name
}

// TestCheckpointUnreadableIsUnknown: a block at the checkpoint height that
// cannot be read or decoded is reported as unreadable, with ok unknown
// (null), never as a mismatch, and is logged at ERROR once. Sync goes on.
// /status uses fixed text, and the log carries the error class.
func TestCheckpointUnreadableIsUnknown(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)
	readErr, fileName := readErrorNamingAFile(t)
	for _, tc := range []struct {
		name   string
		damage func(s *Store) error
		public string // CheckpointStatus.Error
		class  string
	}{
		{"undecodable", func(s *Store) error { return s.db.Put(heightToKey(prefixHeader, cp), make([]byte, 79), nil) },
			"stored header cannot be decoded", "other"},
		{"missing", func(s *Store) error { return s.db.Delete(heightToKey(prefixHeader, cp), nil) },
			"no header stored at this height", "other"},
		{"read error", func(s *Store) error {
			s.failHeaderRead = func(h uint32) error {
				if h == cp {
					return readErr
				}
				return nil
			}
			return nil
		}, "storage read error (see the node log)", "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			s := openSeededStore(t, productionStore, c.first, c.span(c.first, 976100))
			if st := s.CheckpointStatus(); st.State != CheckpointMatch {
				t.Fatalf("before the damage: %+v, want a match", st)
			}
			if err := tc.damage(s); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				st := s.CheckpointStatus()
				if st.State != CheckpointUnreadable || st.OK != nil || st.Error != tc.public || st.StoredHash != "" {
					t.Fatalf("status %+v, want unreadable with ok unknown and error %q", st, tc.public)
				}
			}
			out := logs.String()
			if got := strings.Count(out, logCheckpointUnreadable); got != 1 || strings.Contains(out, logCheckpointMismatch) {
				t.Fatalf("logged unreadable %d times (want 1) or as a mismatch:\n%s", got, out)
			}
			if !strings.Contains(out, fmt.Sprintf("height=%d kind=unreadable error_class=%s", cp, tc.class)) || strings.Contains(out, fileName) {
				t.Fatalf("want checkpoint height, unreadable kind and fixed class without the file name:\n%s", out)
			}
			if err := s.AddHeaders(976101, c.span(976101, 976101)); err != nil {
				t.Fatalf("the real block 976101: %v", err)
			}
		})
	}
}

// TestCheckpointStatusOnHealthyStores: below the checkpoint height the
// result is unknown (not_reached), from the checkpoint height on it is a
// match, and neither logs anything.
func TestCheckpointStatusOnHealthyStores(t *testing.T) {
	c := loadRealChain(t)
	cp := uint32(mainnetCheckpointHeight)
	logs := captureLog(t)
	for name, st := range map[string]CheckpointStatus{
		"a fresh store":            tmpStore(t).CheckpointStatus(),
		"a store one block before": openSeededStore(t, productionStore, c.first, c.span(c.first, cp-1)).CheckpointStatus(),
	} {
		if st.State != CheckpointNotReached || st.OK != nil || st.Height != cp || st.Hash != mainnetCheckpointHash {
			t.Errorf("%s: %+v, want not_reached with ok unknown", name, st)
		}
	}
	s := openSeededStore(t, productionStore, c.first, c.span(c.first, cp-1))
	if err := s.AddHeaders(cp, c.span(cp, cp)); err != nil {
		t.Fatal(err)
	}
	if st := s.CheckpointStatus(); st.State != CheckpointMatch || st.OK == nil || !*st.OK || st.StoredHash != "" || st.Error != "" {
		t.Fatalf("at the checkpoint: %+v, want a match", st)
	}
	if out := logs.String(); strings.Contains(out, "level=ERROR") {
		t.Fatalf("a healthy store logged an error:\n%s", out)
	}
}
