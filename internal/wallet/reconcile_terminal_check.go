package wallet

import (
	"context"
	"errors"
	"slices"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// reconcileTerminalSkipReads caps the reads one cycle's backfill spends on
// terminal marks: one per failed row's mark, and for a marked T its own
// record, each parent's record, its proof-store entry, one chunk of its
// outputs (one or two reads), and one per chunk of the page's parent and
// known-row reads. In a dead chain a skipped T takes about six, so a cycle
// skips about a thousand marked rows, ten times the default batch of
// examined rows, at a few thousand indexed local reads: an 86,000-row
// settled wallet walks its pass in under a hundred cycles instead of 860,
// and no cycle grows without bound. No page is read once the cap is reached,
// and a page is cut at its first marked row checked at or past the cap, so a
// cycle passes the cap by at most one page's mark reads (one per row, at most
// the batch) and chunked parent and known reads, plus one marked row's checks
// (at most 4 plus one per parent the mark names).
const reconcileTerminalSkipReads = 6000

// reconcileFillSeek reads one backfill page: seekPage, a variable so a test
// can hand fillPages a page that makes no progress.
var reconcileFillSeek = seekPage

// errReconcileFillStall is a backfill page that ended no pass and gave no row
// to go past: reading on would read the same page again. It fails the
// backfill like a failed page read, and the next cycle looks again.
var errReconcileFillStall = errors.New("the failed scope gave the backfill an empty page")

// fillPages runs the backfill's rows from its cursor in pages of the batch
// size. Each row examined takes one of the batch's slots; a terminal row
// skipped takes none. It stops when the slots or the cycle's terminal reads
// run out, a budget leaves a row for the next cycle, or the pass ends, and
// returns the rows it went past, the position after the last, and whether
// the pass ended. A failed read of any page is returned, with the rows the
// earlier pages went past: the backfill fails the cycle (backfill). So is a
// page that would leave the cursor where it was without ending the pass.
func (c *reconcileCycle) fillPages(ctx context.Context, total int64) (int, reconcileCursor, bool, error) {
	at, examined, slots := c.fillAt, 0, c.r.cfg.Batch
	for {
		page, err := reconcileFillSeek(ctx, c.r.store.FailedPage, "failed", at, total, c.r.cfg.Batch)
		if err != nil {
			return examined, at, false, err
		}
		if len(page.rows) == 0 && !page.end {
			return examined, at, false, errReconcileFillStall
		}
		items, parents, left, err := c.loadFill(ctx, page.rows, slots)
		if err != nil {
			return examined, at, false, err
		}
		n, stop := 0, false
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				return 0, at, false, err
			}
			if it.terminal != nil && !c.terminalStill(it) { // examined after all: it takes a slot
				if left == 0 {
					stop = true
					break
				}
				left--
			}
			if c.queued >= c.r.cfg.Verdicts || !c.fillRow(ctx, it, parents) {
				stop = true
				break
			}
			n++
		}
		examined += n
		if n > 0 {
			at = reconcileCursor{Offset: page.first + n, LastID: items[n-1].row.ID}
		}
		switch {
		case n == len(page.rows) && page.end:
			return examined, at, true, nil
		case stop, n < len(page.rows), left == 0, c.termReads >= reconcileTerminalSkipReads:
			return examined, at, false, nil
		}
		slots = left
	}
}

// loadFill is load for one backfill page, with slots of the batch left: a
// row whose terminal mark holds is not loaded, carries its mark and takes no
// slot; every other row is loaded as before and takes one. The page is cut
// before the first row that needs a slot once none is left, and where the
// cycle's terminal reads run out. It returns the slots left after the page.
func (c *reconcileCycle) loadFill(ctx context.Context, page []*entity.Transaction, slots int) ([]*reconcileItem, reconcileParents, int, error) {
	marks, cut, left := c.terminalMarks(ctx, page, slots)
	page = page[:cut]
	rest := make([]*entity.Transaction, 0, len(page))
	for i, row := range page {
		if marks[i] == nil {
			rest = append(rest, row)
		}
	}
	loaded, parents, err := c.load(ctx, rest)
	if err != nil {
		return nil, parents, 0, err
	}
	if parents.rows == nil {
		parents.rows = make(map[string]*entity.Transaction)
	}
	items := make([]*reconcileItem, 0, len(page))
	for i, row := range page {
		mark := marks[i]
		if mark == nil {
			items, loaded = append(items, loaded[0]), loaded[1:]
			continue
		}
		hash, key, _ := walletTxID(*row.TxID) // checked by terminalMarks
		items = append(items, &reconcileItem{row: row, txid: key, hash: hash, terminal: mark})
	}
	return items, parents, left, nil
}

// terminalMarks reads the page's marks and keeps those that still hold, by
// page index, with where the page is cut and the slots left (loadFill). A
// mark found no longer holding is dropped. Any read fault leaves the row
// unmarked: it is examined.
func (c *reconcileCycle) terminalMarks(ctx context.Context, page []*entity.Transaction, slots int) (map[int]*terminalMark, int, int) {
	store := c.r.store
	marks := make(map[int]*terminalMark)
	keys := make(map[int]string)
	var parentIDs, txids []string
	seen := make(map[string]bool)
	for i, row := range page {
		if row == nil || row.TxID == nil || row.Status != wdk.TxStatusFailed {
			continue
		}
		_, key, err := walletTxID(*row.TxID)
		if err != nil {
			continue
		}
		c.termReads++
		mark, err := readTerminalMark(ctx, store, key)
		if err != nil || mark == nil {
			continue
		}
		marks[i], keys[i] = mark, key
		txids = append(txids, *row.TxID)
		for _, parent := range mark.Parents {
			if !seen[parent] {
				seen[parent] = true
				parentIDs = append(parentIDs, parent)
			}
		}
	}
	var rows map[string]*entity.Transaction
	var known map[string]*entity.KnownTx
	if len(marks) > 0 {
		c.termReads += readChunks(len(parentIDs)) + readChunks(len(txids))
		var err error
		if rows, err = store.WalletTxs(ctx, parentIDs); err == nil {
			known, err = store.KnownTxs(ctx, txids)
		}
		if err != nil {
			c.r.logger.DebugContext(ctx, "wallet reconcile terminal rows not read", "error_class", netguard.ErrorClass(err))
			marks = map[int]*terminalMark{}
		}
	}
	waiting := make(map[string]bool) // parent: still failed with no record
	cut := len(page)
	for i := range page {
		if mark := marks[i]; mark != nil {
			if c.termReads >= reconcileTerminalSkipReads {
				cut = i
				break
			}
			// A live or twin hold comes first, as in fillRow: T is examined and
			// its hold counts it; the mark is kept for when the hold runs out.
			held := c.r.backoff.held(fillLiveKey(keys[i])) || c.r.backoff.held(fillTwinKey(keys[i]))
			if !held && c.terminalHolds(ctx, page[i], keys[i], mark, rows, known[*page[i].TxID], waiting) {
				continue
			}
			delete(marks, i)
			if !held {
				c.dropTerminal(ctx, keys[i])
			}
		}
		if slots == 0 {
			cut = i
			break
		}
		slots--
	}
	for i := range marks {
		if i >= cut {
			delete(marks, i)
		}
	}
	return marks, cut, slots
}

func readChunks(n int) int { return (n + reconcileReadChunk - 1) / reconcileReadChunk }

// terminalHolds reports whether T's mark still holds: T has no dead record,
// each parent it names is a failed wallet row with no dead record, and T
// itself still shows nothing its examination would act on (terminalOwn).
func (c *reconcileCycle) terminalHolds(ctx context.Context, row *entity.Transaction, txid string, mark *terminalMark, rows map[string]*entity.Transaction, known *entity.KnownTx, waiting map[string]bool) bool {
	c.termReads++
	if record, err := readDeadRecord(ctx, c.r.store, txid); err != nil || record != nil {
		return false
	}
	for _, parent := range mark.Parents {
		if held, ok := waiting[parent]; ok {
			if !held {
				return false
			}
			continue
		}
		parentRow := rows[parent]
		held := parentRow != nil && parentRow.Status == wdk.TxStatusFailed
		if held {
			c.termReads++
			record, err := readDeadRecord(ctx, c.r.store, parent)
			held = err == nil && record == nil
		}
		waiting[parent] = held
		if !held {
			return false
		}
	}
	return c.terminalOwn(ctx, row, txid, mark, known)
}

// terminalOwn reports whether T's own state still leads fillRow to fillProve
// with nothing to act on: its known row is there, not completed and with no
// merkle path, and its stored transaction reads back as T, whose inputs
// spend exactly the parents the mark names; the local proof store holds no
// proof of T (read without counting bad_proof, which fillRow counts when it
// examines T); and one of T's outputs is still listed or spent by a wallet
// child, so it is not passed by as nothing to release.
func (c *reconcileCycle) terminalOwn(ctx context.Context, row *entity.Transaction, txid string, mark *terminalMark, known *entity.KnownTx) bool {
	hash, _, err := walletTxID(*row.TxID)
	if err != nil || known == nil || known.Status == wdk.ProvenTxStatusCompleted || len(known.MerklePath) > 0 {
		return false
	}
	tx, err := reconcileTx(known.RawTx)
	if err != nil || tx == nil || !tx.TxID().Equal(*hash) || !slices.Equal(inputSources(tx), mark.Parents) {
		return false
	}
	c.termReads++
	if proof, _, err := c.r.services.readStoredProof(ctx, hash, txid); err != nil || proof != nil {
		return false
	}
	listed, child, _, reads, err := c.fillOutputsAt(ctx, row.ID, 0)
	c.termReads += reads
	return err == nil && (listed || child)
}
