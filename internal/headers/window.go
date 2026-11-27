package headers

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/libsv/go-p2p/wire"
	"github.com/syndtr/goleveldb/leveldb"
)

// priorHeaders is how many headers before a new header the rules read: the
// difficulty floor reads 144 and the difficulty algorithm reads 147.
const priorHeaders = daaWindow + 3

// ruleWindow holds, for a run of consecutive heights, each header's time and
// a running total of work: what the difficulty floor and the difficulty
// algorithm read.
type ruleWindow struct {
	base  uint32     // height of times[0]
	times []int64    // header times in seconds, indexed by height - base
	cum   []*big.Int // cum[i] = total work of heights base .. base+i-1; cum[0] = 0
}

func newRuleWindow(base uint32, capacity int) *ruleWindow {
	w := &ruleWindow{base: base, times: make([]int64, 0, capacity), cum: make([]*big.Int, 1, capacity+1)}
	w.cum[0] = new(big.Int)
	return w
}

// push appends the header at height base+len(times).
func (w *ruleWindow) push(time int64, work *big.Int) {
	w.times = append(w.times, time)
	w.cum = append(w.cum, new(big.Int).Add(w.cum[len(w.cum)-1], work))
}

// has reports whether every height from lo to hi (inclusive) is in the window.
func (w *ruleWindow) has(lo, hi uint32) bool {
	return lo >= w.base && lo <= hi && uint64(hi) < uint64(w.base)+uint64(len(w.times))
}

func (w *ruleWindow) time(h uint32) int64 { return w.times[h-w.base] }

// workSum returns the total work of heights lo to hi (inclusive); the caller
// has checked has(lo, hi).
func (w *ruleWindow) workSum(lo, hi uint32) *big.Int {
	return new(big.Int).Sub(w.cum[hi-w.base+1], w.cum[lo-w.base])
}

// checkFloor rejects the header at height h if its work is below a quarter of
// the average work of the 144 headers before it. It applies only when all 144
// are in the window. The comparison is exact: work < sum/(144*4) exactly when
// work*576 < sum.
func (w *ruleWindow) checkFloor(h uint32, work *big.Int) error {
	if h < floorWindow || !w.has(h-floorWindow, h-1) {
		return nil
	}
	sum := w.workSum(h-floorWindow, h-1)
	scaled := new(big.Int).Mul(work, big.NewInt(floorWindow*floorDivisor))
	if scaled.Cmp(sum) >= 0 {
		return nil
	}
	avg := new(big.Int).Quo(sum, big.NewInt(floorWindow))
	return fmt.Errorf("%w: work %s at height %d, the %d headers before it average %s",
		ErrDifficultyFloor, work, h, floorWindow, avg)
}

// ruleCheck applies the header rules to one batch of consecutive headers, in
// the order AddHeaders and ReorgTo validate them, and holds the observe-only
// difficulty results until the caller has committed the batch.
type ruleCheck struct {
	rules    *chainRules
	skipHash bool
	next     uint32      // height of the next header to check
	win      *ruleWindow // nil when no header in the batch is above the checkpoint
	observed []bitsObservation
}

// newRuleCheck prepares to check n headers starting at height start, which
// attach to the store's chain at height start-1. The caller holds s.mu. The
// window of earlier headers is read only when the batch reaches above the
// checkpoint, the only place the floor and the difficulty check apply.
func (s *Store) newRuleCheck(start uint32, n int) (*ruleCheck, error) {
	c := &ruleCheck{rules: s.rules, skipHash: s.skipPoW, next: start}
	if n == 0 || uint64(start)+uint64(n)-1 <= uint64(s.rules.checkpoint.height) {
		return c, nil
	}
	win, err := s.loadRuleWindow(start, n)
	if err != nil {
		return nil, err
	}
	c.win = win
	return c, nil
}

// loadRuleWindow reads the up-to-147 stored headers just below height start.
// A store holds every height from genesis to its tip, so a missing or
// unreadable header means a damaged store; the window then starts above it,
// and a rule that needs the missing height is skipped rather than failing the
// batch, so a damaged store does not stop syncing.
func (s *Store) loadRuleWindow(start uint32, n int) (*ruleWindow, error) {
	lo := uint32(0)
	if start > priorHeaders {
		lo = start - priorHeaders
	}
	var times []int64
	var works []*big.Int
	for h := start; h > lo; {
		h--
		raw, err := s.db.Get(heightToKey(prefixHeader, h), nil)
		if errors.Is(err, leveldb.ErrNotFound) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read header at %d: %w", h, err)
		}
		var hdr wire.BlockHeader
		if len(raw) != 80 || hdr.Deserialize(bytes.NewReader(raw)) != nil {
			break
		}
		times = append(times, hdr.Timestamp.Unix())
		works = append(works, WorkForHeader(&hdr))
	}
	win := newRuleWindow(start-uint32(len(times)), len(times)+n)
	for i := len(times) - 1; i >= 0; i-- {
		win.push(times[i], works[i])
	}
	return win, nil
}

// checkCheckpointKept is ReorgTo's checkpoint rule: it refuses a reorg that
// would end the chain at newTip, below the checkpoint height, when the store
// holds the checkpoint block. A competing chain that reaches the checkpoint
// height has already been checked to hold the checkpoint block there. If the
// store holds another block at that height (written on a stale branch before
// the checkpoint was set), or the stored block cannot be read, the reorg is
// not refused here, so such a store can still move to the checkpoint's chain.
// The caller holds s.mu.
func (s *Store) checkCheckpointKept(newTip uint32) error {
	cp := s.rules.checkpoint
	if newTip >= cp.height || s.tip < cp.height {
		return nil
	}
	stored, err := s.hashAtHeight(cp.height)
	if err != nil || *stored != cp.hash {
		return nil
	}
	return fmt.Errorf("%w: the new chain ends at height %d and would drop checkpoint block %s at height %d",
		ErrCheckpointMismatch, newTip, cp.hash, cp.height)
}

// check applies every rule to hdr, the header at height c.next, and advances.
func (c *ruleCheck) check(hdr *wire.BlockHeader) error {
	h := c.next
	if err := checkProofOfWork(hdr, c.rules.powLimit, c.skipHash); err != nil {
		return err
	}
	cp := c.rules.checkpoint
	if h == cp.height {
		if got := hdr.BlockHash(); got != cp.hash {
			return fmt.Errorf("%w: block %s at height %d, the checkpoint is %s", ErrCheckpointMismatch, got, h, cp.hash)
		}
	}
	if c.win != nil {
		work := WorkForHeader(hdr)
		if h > cp.height {
			if err := c.win.checkFloor(h, work); err != nil {
				return err
			}
			if want, ok := c.win.expectedBits(h, c.rules); ok {
				c.observed = append(c.observed, bitsObservation{height: h, hdr: hdr, want: want})
			}
		}
		c.win.push(hdr.Timestamp.Unix(), work)
	}
	c.next++
	return nil
}
