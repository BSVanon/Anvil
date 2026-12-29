package wallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// The reconciler parses stored bytes through these, behind a recover, so one
// row's damaged bytes are that row's error and never stop a cycle. They are
// variables so a test can make one row's parse fail or panic (the pattern of
// internal/overlay/storage/beef.go).
var (
	reconcileParseTx   = transaction.NewTransactionFromBytes
	reconcileParseBEEF = transaction.NewBeefFromBytes
)

func reconcileTx(raw []byte) (tx *transaction.Transaction, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			tx, err = nil, errors.New("parsing a stored transaction panicked")
		}
	}()
	return reconcileParseTx(raw)
}

func reconcileBEEF(raw []byte) (beef *transaction.Beef, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			beef, err = nil, errors.New("parsing a stored BEEF panicked")
		}
	}()
	return reconcileParseBEEF(raw)
}

// reconcileParents is what a page's inputs are resolved against: the wallet
// rows of the parents they spend, the dead records of the parents that are
// pending or failed, and the parents whose record could not be read.
type reconcileParents struct {
	rows       map[string]*entity.Transaction
	records    map[string]*DeadTxRecord
	unreadable map[string]bool
}

// load reads, for the rows to examine, each T's known-transaction row and
// raw transaction, the wallet rows of every parent its inputs spend, and the
// dead records of parents that are pending or failed. Large blobs are
// dropped as soon as the raw transaction is parsed, except for the sweeps a
// re-post may need.
//
// One bad row stops nothing: a raw transaction that does not parse (or
// panics the parser) leaves that T without one, an error row; a parent's
// record that cannot be read makes only that parent's children wait, as
// errors. Only a failed storage read fails the cycle.
func (c *reconcileCycle) load(ctx context.Context, page []*entity.Transaction) ([]*reconcileItem, reconcileParents, error) {
	store := c.r.store
	parents := reconcileParents{records: make(map[string]*DeadTxRecord), unreadable: make(map[string]bool)}
	items := make([]*reconcileItem, 0, len(page))
	txids := make([]string, 0, len(page))
	for _, row := range page {
		it := &reconcileItem{row: row}
		if row.TxID != nil {
			if hash, key, err := walletTxID(*row.TxID); err == nil {
				it.hash, it.txid = hash, key
				txids = append(txids, *row.TxID)
			}
		}
		items = append(items, it)
	}
	known, err := store.KnownTxs(ctx, txids)
	if err != nil {
		return nil, parents, fmt.Errorf("read known transactions: %w", err)
	}
	var parentIDs []string
	seenParent := make(map[string]bool)
	for _, it := range items {
		if it.row.TxID != nil {
			it.known = known[*it.row.TxID]
		}
		if it.known != nil && it.hash != nil && len(it.known.RawTx) > 0 {
			if tx, err := reconcileTx(it.known.RawTx); err == nil && tx != nil && tx.TxID().Equal(*it.hash) {
				it.tx = tx
			}
		}
		if !hasLabel(it.row.Labels, sweepLabel) {
			it.row.InputBEEF = nil
			if it.known != nil {
				it.known.InputBEEF = nil
			}
		}
		if it.tx == nil {
			continue
		}
		for _, input := range it.tx.Inputs {
			if input.SourceTXID == nil {
				continue
			}
			if parent := input.SourceTXID.String(); !seenParent[parent] {
				seenParent[parent] = true
				parentIDs = append(parentIDs, parent)
			}
		}
	}
	parents.rows, err = store.WalletTxs(ctx, parentIDs)
	if err != nil {
		return nil, parents, fmt.Errorf("read wallet parents: %w", err)
	}
	for txid, parent := range parents.rows {
		if parent.Status != wdk.TxStatusFailed && !inReconcileScope(parent.Status) {
			continue
		}
		record, err := readDeadRecord(ctx, store, txid)
		switch {
		case err != nil:
			c.r.logger.DebugContext(ctx, "wallet reconcile dead record unreadable", "error_class", netguard.ErrorClass(err))
			parents.unreadable[txid] = true
		case record != nil:
			parents.records[txid] = record
		}
	}
	return items, parents, nil
}

func hasLabel(labels []string, label string) bool {
	for _, have := range labels {
		if have == label {
			return true
		}
	}
	return false
}

// errReconcileSeek is a cycle that could not find its place in the pending
// scope because rows kept moving while it looked: it fails, and the next
// cycle looks again.
var errReconcileSeek = errors.New("the pending scope moved while the reconciler looked for its place")

// reconcileSeekProbes bounds the one-row reads of a place search: a binary
// search over at most 2^63 rows.
const reconcileSeekProbes = 64

// reconcilePage is the rows a cycle may examine: those after the cursor's
// last row, at most a batch of them.
type reconcilePage struct {
	rows  []*entity.Transaction
	first int  // the scope offset of rows[0]
	end   bool // no pending row follows rows
}

// seek reads the rows that continue the pass after cursor.LastID. The
// toolbox's read API pages by offset only: it has no id-range condition, so
// true keyset paging is not available. The offset is a hint: the page is read
// from one row before it, and taken only when that row is at or before
// LastID and the page reaches past LastID or the end of the scope. When rows
// below the cursor left the scope (or entered it) the offset is off, and the
// place is found again by a binary search over the id-sorted scope, one row
// per read. A row that enters the scope with an id at or below LastID is
// examined in the next pass.
func (c *reconcileCycle) seek(ctx context.Context, cursor reconcileCursor, total int64) (reconcilePage, error) {
	return seekPage(ctx, c.r.store.PendingPage, "pending", cursor, total, c.r.cfg.Batch)
}

// reconcilePageReader reads one id-ordered page of a scope.
type reconcilePageReader func(ctx context.Context, offset, limit int) ([]*entity.Transaction, error)

// seekPage is seek over any id-ordered scope that read pages: the pending
// scope, or the backfill's failed scope. what names the scope in errors.
func seekPage(ctx context.Context, read reconcilePageReader, what string, cursor reconcileCursor, total int64, batch int) (reconcilePage, error) {
	if cursor.LastID == 0 {
		rows, err := read(ctx, 0, batch)
		if err != nil {
			return reconcilePage{}, fmt.Errorf("read %s wallet transactions: %w", what, err)
		}
		return reconcilePage{rows: rows, end: len(rows) < batch || int64(len(rows)) >= total}, nil
	}
	limit := batch + 1
	start := max(cursor.Offset-1, 0)
	page, err := read(ctx, start, limit)
	if err != nil {
		return reconcilePage{}, fmt.Errorf("read %s wallet transactions: %w", what, err)
	}
	skip, ok := seekAligned(page, start, limit, cursor.LastID)
	if !ok {
		lo, hi := 0, int(total)
		for probes := 0; lo < hi; probes++ {
			if probes == reconcileSeekProbes {
				return reconcilePage{}, errReconcileSeek
			}
			mid := lo + (hi-lo)/2
			one, err := read(ctx, mid, 1)
			if err != nil {
				return reconcilePage{}, fmt.Errorf("read %s wallet transactions: %w", what, err)
			}
			if len(one) == 1 && one[0].ID <= cursor.LastID {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		start = max(lo-1, 0)
		if page, err = read(ctx, start, limit); err != nil {
			return reconcilePage{}, fmt.Errorf("read %s wallet transactions: %w", what, err)
		}
		if skip, ok = seekAligned(page, start, limit, cursor.LastID); !ok {
			return reconcilePage{}, errReconcileSeek
		}
	}
	rows := page[skip:]
	end := len(rows) <= batch && (len(page) < limit || int64(start+len(page)) >= total)
	if len(rows) > batch {
		rows = rows[:batch]
	}
	return reconcilePage{rows: rows, first: start + skip, end: end}, nil
}

// seekAligned reports whether a page read from start continues the pass
// after lastID, and how many of its leading rows are at or before lastID.
func seekAligned(page []*entity.Transaction, start, limit int, lastID uint) (int, bool) {
	skip := 0
	for skip < len(page) && page[skip].ID <= lastID {
		skip++
	}
	switch {
	case skip == len(page) && len(page) == limit:
		// Rows entered the scope below lastID: its place is further on. This
		// holds from start 0 too: a full page wholly at or before lastID
		// leaves no row to take, and taking it would read the same page again.
		return 0, false
	case start == 0:
		return skip, true
	case len(page) == 0 || page[0].ID > lastID:
		// Rows before start left the scope: rows after lastID may lie
		// before start.
		return 0, false
	}
	return skip, true
}
