package wallet

import (
	"math"
	"time"

	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
)

// conflictPin is the block that holds a conflicting transaction X, as X's
// checked proof named it from local headers: its hash (display hex) and
// height.
//
// A CONFLICT-D verdict rests on X's block staying on this node's chain at
// least the conflict depth below the tip. The chain can move between the
// decision and the write (a reorg, or facts cached earlier in the cycle),
// so every write that rests on X is pinned: right before a dead record is
// written or a failure is applied, and right before and right after each
// single output release (relinquish, reconcile_relinquish.go), the local
// header at the pin's height must still be that block, at least the
// conflict depth deep. No network call is made. Otherwise that write is not
// made, the row stays unsettled, and the mismatch is counted conflict_moved;
// a later cycle decides again on fresh evidence. A release already made when
// the check after it fails stays made; nothing is undone. The stop is per
// release loop: after a mismatch that loop releases nothing more of the
// record, but if the chain moves back within the same cycle, a later backfill
// attempt can release with a pin that holds again. A call the wallet refuses
// is not followed by a pin check, so a record can be reported stuck while an
// output is still listed (nothing is released).
//
// A DEAD-ANCESTOR rests on its root conflict too: its dead record carries the
// root conflict's pin, copied from its parent's record, and the same checks
// run on it before its record is written, its failure applied, and around
// each of its output releases. A parent's record whose pin no longer holds (or that has none)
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

// pinHolds reports, from local headers only, whether the active chain's
// block at pin's height is still pin's block, at least depth blocks deep. The
// tip and that block are read together under the header store's read lock
// (headers.Store.HoldsBlockAtDepth). Any fault, an empty pin, a hash not in
// display hex, or a height above the tip is false.
func (s *AnvilServices) pinHolds(pin conflictPin, depth int) bool {
	if s == nil || s.headerStore == nil || pin.hash == "" {
		return false
	}
	hash, err := p2pchainhash.NewHashFromStr(pin.hash)
	if err != nil || hash.String() != pin.hash {
		return false
	}
	return s.headerStore.HoldsBlockAtDepth(hash, pin.height, uint32(min(max(depth, 1), math.MaxUint32)))
}

// conflictHolds is pinHolds at the configured conflict depth, for a write
// that rests on a conflict, direct or a dead ancestor's root.
func (c *reconcileCycle) conflictHolds(pin conflictPin) bool {
	return c.r.services.pinHolds(pin, c.r.cfg.ConflictDepth)
}
