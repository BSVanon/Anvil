package wallet

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/BSVanon/Anvil/internal/headers"
)

// Chain reorganisations. The toolbox completes a wallet transaction T with a
// merkle proof that names a block. When that block leaves this node's chain,
// the toolbox's own reorg handler (storage.Provider.HandleReorg, the call
// its monitor makes on a reorg event) clears the proof of every known
// transaction in the block and moves it to status reorg, attempts reset. It
// changes neither T's wallet row, which stays completed, nor T's outputs,
// which stay listed as mined: fundable, and picked first when funding
// (go-wallet-toolbox v0.192.3). The toolbox has no call that lists them
// otherwise. Anvil runs no toolbox monitor, so the reconciler does it, in
// three steps at the start of every cycle (reorgStep):
//
//   - the feed: each reorg the header store adopts (headers.ReorgNotice) is
//     queued by the loop and handed to HandleReorg, its orphaned blocks in
//     display hex, the form every proof writer stores;
//   - the catch-up (catchUp): stored proofs are checked against local
//     headers from a durable checkpoint, so a reorg whose notice was missed
//     (the process was down, or a notice was dropped) is handled too;
//   - the reorg pass (reconcile_reorg_pass.go): each completed wallet
//     transaction whose known row is in status reorg is examined again with
//     the pending pass's evidence and decision code. It completes again with
//     a header-checked proof on this node's chain, fails on CONFLICT-D (a
//     conflict at least the conflict depth deep, pinned) or DEAD-ANCESTOR,
//     its dead record written first and its outputs then leaving funding, or
//     is left alone. Its inputs are never restored.
const (
	reconcileReorgQueue = 16   // reorg notices the loop buffers between cycles
	reorgFeedMax        = 1024 // orphaned blocks queued between cycles
	reorgCheckPages     = 10   // proof pages one cycle's catch-up reads
	// reorgOrphanMax is the most orphaned blocks one catch-up step hands the
	// toolbox, and reorgWindowMin the least window a window check covers:
	// both are the deepest reorg the header store adopts.
	reorgOrphanMax = 144
	reorgWindowMin = 144
)

// reorgFeed is the reorgs queued since the last cycle: their orphaned blocks
// and their lowest fork height. It belongs to the loop's goroutine, which
// runs the cycles.
type reorgFeed struct {
	queued bool
	fork   uint32
	hashes map[string]bool
}

// queueReorg queues one reorg notice for the next cycle. Past reorgFeedMax
// blocks the rest are left to the catch-up, whose checkpoint the next cycle
// lowers to the fork.
func (r *Reconciler) queueReorg(notice headers.ReorgNotice) {
	f := &r.feed
	if !f.queued || notice.ForkHeight < f.fork {
		f.fork = notice.ForkHeight
	}
	f.queued = true
	if f.hashes == nil {
		f.hashes = make(map[string]bool)
	}
	for _, hash := range notice.OrphanedHashes {
		if len(f.hashes) >= reorgFeedMax {
			break
		}
		f.hashes[hash.String()] = true
	}
}

// reorgStep runs the cycle's reorg handling before the pending pass: the
// feed, the catch-up, then the reorg pass. A storage or header fault fails
// the cycle. Reconciler.reorgWork records whether the cycle ran any reorg
// step (handed a reorg over, refused one, or ran the reorg pass), so that a
// failed cycle leaves nothing settled on it (Reconciler.publish).
func (c *reconcileCycle) reorgStep(ctx context.Context, rs reorgStore) (*cycleOutcome, error) {
	c.r.reorgWork = false
	if err := c.handleFeed(ctx, rs); err != nil {
		return nil, err
	}
	if err := c.catchUp(ctx, rs); err != nil {
		return nil, err
	}
	outcome, err := c.reorgPass(ctx, rs)
	// The pending pass starts clean: the reorg pass's verdicts are applied.
	c.dead, c.verdicts, c.unsettled, c.left = make(map[string]DeadTxRecord), nil, nil, 0
	return outcome, err
}

// handleFeed hands the queued reorgs to the toolbox. The feed is kept for
// the next cycle when that fails.
func (c *reconcileCycle) handleFeed(ctx context.Context, rs reorgStore) error {
	f := c.r.feed
	if !f.queued {
		return nil
	}
	check, err := readReorgCheck(ctx, c.r.store)
	if err != nil {
		return fmt.Errorf("read reorg checkpoint: %w", err)
	}
	hashes := make([]string, 0, len(f.hashes))
	for hash := range f.hashes {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	if err := c.invalidate(ctx, rs, check, hashes, f.fork); err != nil {
		return err
	}
	c.r.feed = reorgFeed{}
	return nil
}

// invalidate hands orphaned blocks to the toolbox's reorg handler. First the
// checkpoint drops to a window check at the fork, so whatever the handler
// misses is found by the catch-up, and the reorg pass's cursor is marked
// due: the next reorg pass starts from the first row, whenever this cycle
// or a later one (after a failure or a restart) reaches it, and examines
// every row the handler moves.
func (c *reconcileCycle) invalidate(ctx context.Context, rs reorgStore, check reorgCheck, hashes []string, fork uint32) error {
	c.r.reorgWork = true
	if err := writeReorgCheck(ctx, c.r.store, reorgCheck{Height: min(check.Height, fork)}); err != nil {
		return fmt.Errorf("write reorg checkpoint: %w", err)
	}
	if err := writeReorgCursor(ctx, c.r.store, reorgCursor{Due: true}); err != nil {
		return fmt.Errorf("write reorg cursor: %w", err)
	}
	if len(hashes) > 0 {
		if err := rs.HandleReorg(ctx, hashes); err != nil {
			return fmt.Errorf("hand orphaned blocks to the wallet: %w", err)
		}
	}
	c.reorgHandled = true
	c.counts.ReorgBlocks += len(hashes)
	return nil
}

// catchUp checks stored proofs against this node's headers. The checkpoint
// holds when the local header at its height still has its hash: the chain
// at or below it is unchanged since every proof there was checked, so only
// proofs above it are checked. Otherwise (no checkpoint, a reorg handled, a
// missed reorg, or a shorter chain) it becomes a window check: the proofs
// from W = max(144, conflict depth) blocks below its height up to the tip,
// 144 being the deepest reorg the header store adopts. No checkpoint is a
// window check at height 0: a first run checks every proof, so a reorg from
// before this release is repaired too.
//
// A proof whose block hash is not the local hash at its height names an
// orphaned block: the distinct blocks found go to the toolbox's reorg handler
// (invalidate). More than reorgOrphanMax in one step is refused as a header
// fault: counted, nothing handed over, the check left where it was, and the
// wallet not settled. A check reads at most reorgCheckPages pages a cycle and
// resumes at its offset. One that ends clean moves the checkpoint to the tip
// and its hash as read when the check began, unless this cycle handled a
// reorg: then the window is checked again next cycle.
func (c *reconcileCycle) catchUp(ctx context.Context, rs reorgStore) error {
	hs := c.r.services.headerStore
	tip := hs.Tip()
	tipHash, err := localHash(hs, tip)
	if err != nil {
		return err
	}
	check, err := readReorgCheck(ctx, c.r.store)
	if err != nil {
		return fmt.Errorf("read reorg checkpoint: %w", err)
	}
	start := check
	if check.Hash != "" {
		if check.Height > tip {
			check = reorgCheck{Height: tip}
		} else if have, err := localHash(hs, check.Height); err != nil {
			return err
		} else if !strings.EqualFold(have, check.Hash) {
			check = reorgCheck{Height: check.Height}
		}
	} else if check.Height > tip {
		check = reorgCheck{Height: tip}
	}
	base := check.Height
	if check.Hash == "" {
		base -= min(base, uint32(max(reorgWindowMin, c.r.cfg.ConflictDepth)))
	}
	scanned, complete := 0, base >= tip
	orphans := make(map[string]uint32)
	local := make(map[uint32]string)
	for page := 0; page < reorgCheckPages && !complete; page++ {
		rows, err := rs.ProvenPage(ctx, base+1, tip, check.Offset+scanned, reconcileReadChunk)
		if err != nil {
			return fmt.Errorf("read stored proofs: %w", err)
		}
		for _, row := range rows {
			if row == nil || row.BlockHeight == nil || row.BlockHash == nil {
				continue
			}
			height := *row.BlockHeight
			want, ok := local[height]
			if !ok {
				if want, err = localHash(hs, height); err != nil {
					return err
				}
				local[height] = want
			}
			if seen, ok := orphans[*row.BlockHash]; !strings.EqualFold(*row.BlockHash, want) && (!ok || height < seen) {
				orphans[*row.BlockHash] = height
			}
		}
		scanned += len(rows)
		complete = len(rows) < reconcileReadChunk
	}
	next := check
	switch {
	case len(orphans) > reorgOrphanMax:
		c.counts.ReorgRefused++
		c.reorgRefused, c.r.reorgWork = true, true
		return nil
	case len(orphans) > 0:
		hashes, fork := make([]string, 0, len(orphans)), tip
		for hash, height := range orphans {
			hashes = append(hashes, hash)
			fork = min(fork, height)
		}
		sort.Strings(hashes)
		return c.invalidate(ctx, rs, check, hashes, fork-min(fork, 1))
	case !complete:
		next.Offset += scanned
	case c.reorgHandled:
		next.Offset = 0
	default:
		next = reorgCheck{Height: tip, Hash: tipHash}
		c.reorgCaught = true
	}
	if next == start {
		return nil
	}
	if err := writeReorgCheck(ctx, c.r.store, next); err != nil {
		return fmt.Errorf("write reorg checkpoint: %w", err)
	}
	return nil
}

// localHash is the display hex of this node's header at height.
func localHash(hs *headers.Store, height uint32) (string, error) {
	hash, err := hs.HashAtHeight(height)
	if err != nil {
		return "", fmt.Errorf("read the local header at height %d: %w", height, err)
	}
	if hash == nil {
		return "", fmt.Errorf("no local header at height %d", height)
	}
	return hash.String(), nil
}
