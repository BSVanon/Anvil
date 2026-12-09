package wallet

import (
	"bytes"
	"time"

	"github.com/libsv/go-p2p/wire"
)

// conflictPin is the block that holds a conflicting transaction X, as X's
// checked proof named it from local headers: its hash (display hex) and
// height.
//
// A CONFLICT-D verdict rests on X's block staying on this node's chain at
// least the conflict depth below the tip. The chain can move between the
// decision and the write (a reorg, or facts cached earlier in the cycle),
// so every write that rests on X is pinned: right before a dead record is
// written, a failure is applied, or an output is relinquished for a direct
// conflict, the local header at the pin's height must still be that block,
// at least the conflict depth deep. No network call is made. Otherwise
// nothing is written this cycle, the row stays unsettled, and it is counted
// conflict_moved; a later cycle decides again on fresh evidence.
//
// A DEAD-ANCESTOR rests on its root conflict too: its dead record carries the
// root conflict's pin, copied from its parent's record, and the same checks
// run on it before its record is written, its failure applied or its outputs
// released. A parent's record whose pin no longer holds (or that has none)
// is no dead parent for that cycle: a child waits on it, counted
// conflict_moved, and is never failed for it.
type conflictPin struct {
	hash   string
	height uint32
}

// deadRecord is the dead record a CONFLICT-D or DEAD-ANCESTOR decision
// writes, with the root conflict's pin.
func (d reconcileDecision) deadRecord(at time.Time) DeadTxRecord {
	return DeadTxRecord{Root: d.competing, Depth: d.depth, Ancestor: d.parent, At: at,
		RootBlock: d.pin.hash, RootHeight: d.pin.height}
}

// rootPin is the pin of the record's root conflict.
func (r DeadTxRecord) rootPin() conflictPin {
	return conflictPin{hash: r.RootBlock, height: r.RootHeight}
}

// pinHolds reports, from local headers only, whether the header at pin's
// height is still pin's block, at least depth blocks deep. Any fault, an
// empty pin, or a height above the tip is false.
func (s *AnvilServices) pinHolds(pin conflictPin, depth int) bool {
	if s == nil || s.headerStore == nil || pin.hash == "" || pin.height > s.headerStore.Tip() {
		return false
	}
	raw, err := s.headerStore.HeaderAtHeight(pin.height)
	if err != nil {
		return false
	}
	var header wire.BlockHeader
	if err := header.Deserialize(bytes.NewReader(raw)); err != nil {
		return false
	}
	return header.BlockHash().String() == pin.hash && s.depthAt(pin.height) >= depth
}

// conflictHolds is pinHolds at the configured conflict depth, for a write
// that rests on a conflict, direct or a dead ancestor's root.
func (c *reconcileCycle) conflictHolds(pin conflictPin) bool {
	return c.r.services.pinHolds(pin, c.r.cfg.ConflictDepth)
}
