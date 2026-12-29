package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// Terminal failed transactions: settling is about cost and timing. A failed T the
// backfill examined with no record (fillProve, reconcile_backfill_rows.go),
// whose every input spends an output of a wallet parent the toolbox failed
// with no dead record, is decided by assess without a lookup
// (reconcile_assess.go, "pending && !external && !dead"): row 8, waiting on
// a wallet parent, settled and left alone. Nothing but local state can
// change that: a parent getting a dead record (from either pass, or from
// an earlier release after a rollback), a parent leaving the failed status
// (the toolbox completing or unfailing it), T getting a record of its own,
// T getting a proof (a completed known row, a merkle path, or a proof in the
// local proof store), or T's outputs no longer being listed or spent by a
// wallet child. Such a T gets a terminal mark: one key-value entry naming
// its wallet parents, in its own key family that no earlier release reads.
//
// The backfill skips a marked T, takes no batch slot for it and asks nothing
// upstream, while the mark holds: every input of the examination above is
// read again with point reads and still gives row 8 (terminalHolds,
// reconcile_terminal_check.go), T's inputs spend exactly the parents the
// mark names, and no live or twin hold of T runs (those come first, as in
// fillRow). A skipped T is counted as the examination would count it:
// examined and failed_unproven, with the same hold. A mark that no longer
// holds is dropped (a tombstone value) and T is examined as before. A mark
// is only ever this cache of a decision that leaves T alone, and a skip
// leaves the cycle's evidence as T's examination would.
//
// The settling rule (D3 (c), as amended): settling changes how often repair
// looks, and can change when a failed transaction's verdict is reached, never
// what that verdict rests on. Since a skip takes no slot, a cycle can run
// further pages, sharing the cycle's evidence and lookup budget, so a row
// can fit a cycle it would not have shared without settling, and be decided
// sooner (or later). Every verdict is still the same proof-checked one: a
// dead record is written only on a conflict whose proof checks against this
// node's headers at the configured depth, with its block pinned and checked
// again right before the record is written (fillRecord, reconcile_pin.go).
// T's outputs are then released one at a time, the same block checked from
// local headers right before and right after each release (relinquish,
// reconcile_relinquish.go); once it no longer holds, that release loop
// releases nothing more of T and the mismatch is counted conflict_moved. A
// release made before the failed check stays made. A later backfill attempt
// in the same cycle can release more if the pin holds again. A mark itself never
// changes a status, an output, a label or a balance. A T with more than
// reconcileTerminalParents distinct
// parents is never marked: it is examined every pass, as before. A T proven
// unresolvable on upstream evidence (row 9: every input unspent, and nobody
// sees T) is not marked: only a lookup can show a later conflict.
const (
	reconcileTerminalPrefix  = reconcileKeyPrefix + "terminal."
	reconcileTerminalCount   = reconcileKeyPrefix + "terminal_count"
	reconcileTerminalVersion = 1
	// reconcileTerminalParents bounds the parents one mark names, so checking
	// a mark stays a few point reads.
	reconcileTerminalParents = 32
)

var errTerminalCount = errors.New("the stored terminal count is not a count")

// terminalMark is the stored mark: the version, and T's wallet parents in
// display hex, sorted, so writing the same mark again writes the same bytes.
// Dropped is a mark that no longer held.
type terminalMark struct {
	Version int      `json:"v"`
	Parents []string `json:"parents,omitempty"`
	Dropped bool     `json:"dropped,omitempty"`
}

func readTerminalMark(ctx context.Context, store reconcileStore, txid string) (*terminalMark, error) {
	value, ok, err := store.GetKeyValue(ctx, reconcileTerminalPrefix+txid)
	if err != nil || !ok {
		return nil, err
	}
	var mark terminalMark
	if json.Unmarshal(value, &mark) != nil || mark.Version != reconcileTerminalVersion || mark.Dropped ||
		len(mark.Parents) == 0 || len(mark.Parents) > reconcileTerminalParents {
		return nil, nil // no usable mark: T is examined
	}
	return &mark, nil
}

func writeTerminalMark(ctx context.Context, store reconcileStore, txid string, mark terminalMark) error {
	value, err := json.Marshal(mark)
	if err != nil {
		return err
	}
	return store.SetKeyValue(ctx, reconcileTerminalPrefix+txid, value)
}

// skipTerminal handles a marked T at its turn: skipped while no parent it
// names was proven dead earlier in this cycle (terminalStill); otherwise the
// mark is dropped and T is loaded and examined like any other row. A
// skipped T is counted failed_unproven, and its unproven hold renewed once
// it has run out, as fillRow and fillProve do for the same T. It reports
// whether T was skipped, and an error when T could not be loaded.
func (c *reconcileCycle) skipTerminal(ctx context.Context, it *reconcileItem, parents reconcileParents) (bool, error) {
	if c.terminalStill(it) {
		c.counts.BackfillTerminalSkipped++
		c.counts.FailedUnproven++
		if key := fillUnprovenKey(it.txid); !c.r.backoff.heldGen(key, c.r.recordGen) {
			c.r.backoff.failGen(key, c.r.recordGen)
		}
		return true, nil
	}
	c.dropTerminal(ctx, it.txid)
	loaded, more, err := c.load(ctx, []*entity.Transaction{it.row})
	if err != nil {
		return false, err
	}
	*it = *loaded[0]
	maps.Copy(parents.rows, more.rows)
	maps.Copy(parents.records, more.records)
	maps.Copy(parents.unreadable, more.unreadable)
	return false, nil
}

// terminalStill reports whether no parent T's mark names was proven dead
// earlier in this cycle.
func (c *reconcileCycle) terminalStill(it *reconcileItem) bool {
	for _, parent := range it.terminal.Parents {
		if _, dead := c.dead[parent]; dead {
			return false
		}
	}
	return true
}

// dropTerminal replaces a mark that no longer holds by a tombstone. A failed
// write leaves the old mark, which is checked again on its next visit.
func (c *reconcileCycle) dropTerminal(ctx context.Context, txid string) {
	if err := writeTerminalMark(ctx, c.r.store, txid, terminalMark{Version: reconcileTerminalVersion, Dropped: true}); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile terminal mark not dropped", "error_class", netguard.ErrorClass(err))
	}
	c.counts.BackfillTerminalDropped++
}

// markTerminal marks a T fillProve left waiting on its wallet parents, when
// every input spends an output of a failed wallet parent with no record that
// was not proven dead this cycle. A failed write only leaves T unmarked.
func (c *reconcileCycle) markTerminal(ctx context.Context, it *reconcileItem, parents reconcileParents) {
	ids, ok := terminalParents(it, parents, c.dead)
	if !ok {
		return
	}
	if err := writeTerminalMark(ctx, c.r.store, it.txid, terminalMark{Version: reconcileTerminalVersion, Parents: ids}); err != nil {
		c.r.logger.DebugContext(ctx, "wallet reconcile terminal mark not written", "error_class", netguard.ErrorClass(err))
		return
	}
	c.counts.BackfillTerminalMarked++
}

// terminalParents is T's distinct wallet parents, sorted, when each input
// spends an output of a failed wallet parent with no (or no readable) dead
// record that is not in dead.
func terminalParents(it *reconcileItem, parents reconcileParents, dead map[string]DeadTxRecord) ([]string, bool) {
	if it.tx == nil || len(it.tx.Inputs) == 0 {
		return nil, false
	}
	seen := make(map[string]bool)
	var ids []string
	for _, input := range it.tx.Inputs {
		if input.SourceTXID == nil {
			return nil, false
		}
		source := input.SourceTXID.String()
		if seen[source] {
			continue
		}
		parent := parents.rows[source]
		if parent == nil || parent.Status != wdk.TxStatusFailed || parents.records[source] != nil || parents.unreadable[source] {
			return nil, false
		}
		if _, ok := dead[source]; ok {
			return nil, false
		}
		seen[source] = true
		ids = append(ids, source)
	}
	if len(ids) > reconcileTerminalParents {
		return nil, false
	}
	slices.Sort(ids)
	return ids, true
}

// inputSources is tx's distinct input source txids in display hex, sorted as
// a mark stores them; nil when an input names no source.
func inputSources(tx *transaction.Transaction) []string {
	var ids []string
	for _, input := range tx.Inputs {
		if input.SourceTXID == nil {
			return nil
		}
		ids = append(ids, input.SourceTXID.String())
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// readTerminalCount reads the terminal rows of the backfill's last full
// pass: 0 before the first one.
func readTerminalCount(ctx context.Context, store reconcileStore) (int64, error) {
	value, ok, err := store.GetKeyValue(ctx, reconcileTerminalCount)
	if err != nil || !ok {
		return 0, err
	}
	count, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil || count < 0 {
		return 0, errTerminalCount
	}
	return count, nil
}
