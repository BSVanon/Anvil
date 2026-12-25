package headers

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/libsv/go-p2p/chaincfg/chainhash"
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
// the order AddHeaders and ReorgTo validate them. It holds what the batch
// found until the caller has released the store lock (finishRuleCheck): the
// observe-only difficulty results, the violations kept in observe mode, and
// any damage in the stored window.
type ruleCheck struct {
	rules      *chainRules
	skipHash   bool
	observe    bool        // keep a header that breaks a rule, as a violation (SetRulesEnforced)
	next       uint32      // height of the next header to check
	win        *ruleWindow // nil when no header in the batch is above floorHeight
	now        int64       // the node's clock when the batch began, Unix seconds (floorExempt)
	observed   []bitsObservation
	violations []ruleViolation
	damage     *storeDamage
	committed  bool // set by the caller once the batch is stored
}

// newRuleCheck prepares to check n headers starting at height start, which
// attach to the store's chain at height start-1, the block whose hash is
// top. The caller holds s.mu. The window of earlier headers is read only
// when the batch reaches above the checkpoint, the only place the floor and
// the difficulty check apply. It cannot fail: damage in the stored window
// only shortens the window.
func (s *Store) newRuleCheck(start uint32, n int, top chainhash.Hash) *ruleCheck {
	c := &ruleCheck{rules: s.rules, skipHash: s.skipPoW, observe: s.observeRules, next: start, now: time.Now().Unix()}
	if n == 0 || uint64(start)+uint64(n)-1 <= uint64(s.rules.floorHeight()) {
		return c
	}
	c.win, c.damage = s.loadRuleWindow(start, n, top)
	return c
}

// loadRuleWindow reads the up-to-147 stored headers just below height start
// and checks that they are the chain the batch extends: the header at
// start-1 must hash to top, and each header below it to the PrevBlock of the
// header above it. A store holds every height from genesis to its tip, each
// linked to the one below, so a missing, unreadable, undecodable or unlinked
// header is damage. The window then starts above the first damaged height
// below start, so the rules read only headers proven to be that chain, and a
// rule that needs a height outside the window is skipped for that header.
// Damage never fails the batch, so it cannot stop sync; it is returned for
// /status and the log (health.go).
func (s *Store) loadRuleWindow(start uint32, n int, top chainhash.Hash) (*ruleWindow, *storeDamage) {
	lo := uint32(0)
	if start > priorHeaders {
		lo = start - priorHeaders
	}
	var times []int64
	var works []*big.Int
	var damage *storeDamage
	want := top
	for h := start; h > lo; {
		h--
		hdr, kind, err := s.readStoredHeader(h)
		if err == nil {
			if got := hdr.BlockHash(); got != want {
				kind, err = damageUnlinked, fmt.Errorf("%w: stored block %s, the chain above it links to %s", errUnlinked, got, want)
			}
		}
		if err != nil {
			damage = &storeDamage{height: h, kind: kind, err: err}
			break
		}
		times = append(times, hdr.Timestamp.Unix())
		works = append(works, WorkForHeader(hdr))
		want = hdr.PrevBlock
	}
	win := newRuleWindow(start-uint32(len(times)), len(times)+n)
	for i := len(times) - 1; i >= 0; i-- {
		win.push(times[i], works[i])
	}
	return win, damage
}

// readStoredHeader reads and decodes the stored header at height h, for the
// rule window and the checkpoint check, or returns the kind of damage that
// stops it. A database error is returned as it is, for the log; /status
// shows only publicErrorText of it.
func (s *Store) readStoredHeader(h uint32) (*wire.BlockHeader, string, error) {
	var raw []byte
	var err error
	if s.failHeaderRead != nil {
		err = s.failHeaderRead(h)
	}
	if err == nil {
		raw, err = s.db.Get(heightToKey(prefixHeader, h), nil)
	}
	switch {
	case errors.Is(err, leveldb.ErrNotFound):
		return nil, damageMissing, errNotStored
	case err != nil:
		return nil, damageUnreadable, err
	case len(raw) != 80:
		return nil, damageUndecodable, fmt.Errorf("%w: %d bytes stored, a header is 80", errUndecodable, len(raw))
	}
	var hdr wire.BlockHeader
	if err := hdr.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, damageUndecodable, fmt.Errorf("%w: %w", errUndecodable, err)
	}
	return &hdr, "", nil
}

// checkCheckpointKept is ReorgTo's checkpoint rule: it refuses a reorg that
// would end the chain c has checked below the checkpoint height, when the
// store holds the checkpoint block. A competing chain that reaches the
// checkpoint height has already been checked to hold the checkpoint block
// there. If the store holds another block at that height (written on a stale
// branch before the checkpoint was set), or the stored block cannot be read,
// the reorg is not refused here, so such a store can still move to the
// checkpoint's chain. In observe mode the reorg goes ahead and the refusal is
// counted as a violation. The caller holds s.mu.
func (s *Store) checkCheckpointKept(c *ruleCheck) error {
	newTip := c.next - 1
	for _, cp := range s.rules.checkpoints() {
		if newTip >= cp.height || s.tip < cp.height {
			continue
		}
		stored, err := s.hashAtHeight(cp.height)
		if err != nil || *stored != cp.hash {
			continue
		}
		if err := c.enforce(cp.height, cp.hash, ruleCheckpoint, fmt.Errorf(
			"%w: the new chain ends at height %d and would drop checkpoint block %s at height %d",
			ErrCheckpointMismatch, newTip, cp.hash, cp.height)); err != nil {
			return err
		}
	}
	return nil
}

// check applies every rule to hdr, the header at height c.next, and advances.
// In observe mode a header that breaks a rule is kept and counted as a
// violation, but it is still rejected for what the store rejected before
// these rules (v3.6.2): a target that decodes to zero or below, or a hash
// above its target (legacyProofOfWork).
func (c *ruleCheck) check(hdr *wire.BlockHeader) error {
	h := c.next
	if err := checkProofOfWork(hdr, c.rules.powLimit, c.skipHash); err != nil {
		if !c.observe || !errors.Is(err, ErrTargetOutOfRange) {
			return err
		}
		if legacyErr := legacyProofOfWork(hdr, c.skipHash); legacyErr != nil {
			return legacyErr
		}
		c.violate(h, hdr.BlockHash(), ruleTargetRange, err)
	}
	for _, cp := range c.rules.checkpoints() {
		if h != cp.height {
			continue
		}
		if got := hdr.BlockHash(); got != cp.hash {
			err := fmt.Errorf("%w: block %s at height %d, the checkpoint is %s", ErrCheckpointMismatch, got, h, cp.hash)
			if err := c.enforce(h, got, ruleCheckpoint, err); err != nil {
				return err
			}
		}
	}
	if c.win != nil {
		work := WorkForHeader(hdr)
		if h > c.rules.floorHeight() {
			t := hdr.Timestamp.Unix()
			if !c.win.floorExempt(h, t, c.now, c.rules) {
				if err := c.win.checkFloor(h, work); err != nil {
					if err := c.enforce(h, hdr.BlockHash(), ruleFloor, err); err != nil {
						return err
					}
				}
			}
			if want, ok := c.win.expectedBitsAt(h, t, c.rules); ok {
				c.observed = append(c.observed, bitsObservation{height: h, hdr: hdr, want: want})
			}
		}
		c.win.push(hdr.Timestamp.Unix(), work)
	}
	c.next++
	return nil
}

// enforce returns err, a broken rule, in enforce mode. In observe mode it
// counts err as a violation by the block hash at height h and returns nil, so
// the header is kept.
func (c *ruleCheck) enforce(h uint32, hash chainhash.Hash, rule string, err error) error {
	if !c.observe {
		return err
	}
	c.violate(h, hash, rule, err)
	return nil
}

func (c *ruleCheck) violate(h uint32, hash chainhash.Hash, rule string, err error) {
	c.violations = append(c.violations, ruleViolation{height: h, hash: hash, rule: rule, err: err})
}
