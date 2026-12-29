package headers

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/libsv/go-p2p/wire"
)

// mismatchLogInterval is the least time between two log lines about headers
// whose bits differ from the exact difficulty algorithm.
const mismatchLogInterval = time.Minute

// DifficultyCheckStats is the /status view of the observe-only difficulty
// check: each header stored above the checkpoint is compared with the bits
// the exact difficulty algorithm (daa.go) requires of it. A difference is
// counted and logged, and the header is kept: this check never rejects.
// Counts start at zero when the node starts; a header rewritten by a reorg
// is counted again.
type DifficultyCheckStats struct {
	Mode         string              `json:"mode"` // always "observe"
	Checked      uint64              `json:"checked"`
	Mismatches   uint64              `json:"mismatches"`
	LastMismatch *DifficultyMismatch `json:"last_mismatch,omitempty"`
}

// DifficultyMismatch describes the most recent header whose bits differed
// from what the difficulty algorithm requires.
type DifficultyMismatch struct {
	Height       uint32 `json:"height"`
	Hash         string `json:"hash"`
	ExpectedBits string `json:"expected_bits"`
	ActualBits   string `json:"actual_bits"`
	At           string `json:"at"`
}

// bitsObservation is one header's difficulty check, recorded once its batch
// is committed.
type bitsObservation struct {
	height uint32
	hdr    *wire.BlockHeader
	want   uint32
}

type difficultyObserver struct {
	mu         sync.Mutex
	checked    uint64
	mismatches uint64
	last       *DifficultyMismatch
	lastLog    time.Time
	suppressed uint64 // mismatches since the last log line that it did not report

	now  func() time.Time
	warn func(msg string, args ...any)
}

func newDifficultyObserver() *difficultyObserver {
	return &difficultyObserver{
		now:  time.Now,
		warn: func(msg string, args ...any) { slog.Default().Warn(msg, args...) },
	}
}

// record counts the observations of a committed batch and logs a mismatch at
// most once per mismatchLogInterval, with the number it held back since the
// previous line. The whole batch is recorded at one time, so at most one of
// its mismatches is logged.
func (o *difficultyObserver) record(obs []bitsObservation) {
	if len(obs) == 0 {
		return
	}
	var logArgs []any
	o.mu.Lock()
	now := o.now()
	for _, ob := range obs {
		o.checked++
		if ob.hdr.Bits == ob.want {
			continue
		}
		o.mismatches++
		hash := ob.hdr.BlockHash()
		expectedBits := fmt.Sprintf("0x%08x", ob.want)
		actualBits := fmt.Sprintf("0x%08x", ob.hdr.Bits)
		o.last = &DifficultyMismatch{
			Height:       ob.height,
			Hash:         hash.String(),
			ExpectedBits: expectedBits,
			ActualBits:   actualBits,
			At:           now.UTC().Format(time.RFC3339),
		}
		if !o.lastLog.IsZero() && now.Sub(o.lastLog) < mismatchLogInterval {
			o.suppressed++
			continue
		}
		logArgs = []any{
			"height", ob.height,
			"expected_bits", expectedBits, "actual_bits", actualBits,
			"mismatches", o.mismatches, "not_logged_since_last", o.suppressed,
		}
		o.lastLog = now
		o.suppressed = 0
	}
	o.mu.Unlock()
	if logArgs != nil {
		o.warn("header bits differ from the exact difficulty algorithm (observe only: header kept)", logArgs...)
	}
}

func (o *difficultyObserver) snapshot() DifficultyCheckStats {
	o.mu.Lock()
	defer o.mu.Unlock()
	st := DifficultyCheckStats{Mode: "observe", Checked: o.checked, Mismatches: o.mismatches}
	if o.last != nil {
		m := *o.last
		st.LastMismatch = &m
	}
	return st
}

// DifficultyCheck returns the observe-only difficulty check's counters.
func (s *Store) DifficultyCheck() DifficultyCheckStats {
	return s.diff.snapshot()
}
