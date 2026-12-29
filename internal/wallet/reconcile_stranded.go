package wallet

import (
	"context"
	"errors"
	"strconv"

	"github.com/BSVanon/Anvil/internal/netguard"
)

var errStrandedCount = errors.New("the stored stranded count is not a count")

// The stranded gauge (row 11, report-only): a stranded coin is a completed
// wallet output, verified unspent on chain, that a dead wallet transaction
// still claims. The failure keeps it claimed, so the wallet will not spend
// it. Nothing here changes a coin: no restore, abort, unfail or output
// re-creation (I2).
//
// The gauge counts distinct outpoints. Each is named by the dead verdict
// that strands it (strandedOutpoints, the outpoints strandedInputs counts):
// a failure the pending pass applied, or a record the backfill wrote. Each
// outpoint gets one key-value marker, written once, and the gauge is their
// count, kept beside them. An outpoint already marked is never counted again.

// recordStranded folds this cycle's stranded outpoints into the gauge and
// returns it; false when the gauge could not be read or written. The count
// is written before the markers: a crash between the two counts an outpoint
// that is not marked, never hides one. A marker read or write that fails
// leaves its outpoint uncounted this cycle.
func (c *reconcileCycle) recordStranded(ctx context.Context) (int64, bool) {
	store := c.r.store
	var fresh []string
	seen := make(map[string]bool, len(c.strandedAt))
	for _, outpoint := range c.strandedAt {
		if seen[outpoint] {
			continue
		}
		seen[outpoint] = true
		_, marked, err := store.GetKeyValue(ctx, reconcileStrandedPrefix+outpoint)
		if err != nil {
			c.r.logger.DebugContext(ctx, "wallet reconcile stranded marker unreadable", "error_class", netguard.ErrorClass(err))
			continue
		}
		if !marked {
			fresh = append(fresh, outpoint)
		}
	}
	count, err := readStrandedCount(ctx, store)
	if err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile stranded count unreadable", "error_class", netguard.ErrorClass(err))
		return 0, false
	}
	if len(fresh) == 0 {
		return count, true
	}
	count += int64(len(fresh))
	if err := store.SetKeyValue(ctx, reconcileStrandedCount, []byte(strconv.FormatInt(count, 10))); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile stranded count not written", "error_class", netguard.ErrorClass(err))
		return 0, false
	}
	c.counts.Stranded = len(fresh)
	for _, outpoint := range fresh {
		if err := store.SetKeyValue(ctx, reconcileStrandedPrefix+outpoint, []byte("1")); err != nil {
			c.r.logger.DebugContext(ctx, "wallet reconcile stranded marker not written", "error_class", netguard.ErrorClass(err))
		}
	}
	return count, true
}

// readStrandedCount reads the gauge: 0 before the first stranded coin.
func readStrandedCount(ctx context.Context, store reconcileStore) (int64, error) {
	value, ok, err := store.GetKeyValue(ctx, reconcileStrandedCount)
	if err != nil || !ok {
		return 0, err
	}
	count, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil || count < 0 {
		return 0, errStrandedCount
	}
	return count, nil
}
