package wallet

import (
	"bytes"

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
type conflictPin struct {
	hash   string
	height uint32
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
// that rests on a direct conflict.
func (c *reconcileCycle) conflictHolds(pin conflictPin) bool {
	return c.r.services.pinHolds(pin, c.r.cfg.ConflictDepth)
}
