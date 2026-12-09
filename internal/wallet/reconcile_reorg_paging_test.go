package wallet

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// ReorgCount counts the fake store's known rows in status reorg.
func (s harnessReorgStore) ReorgCount(context.Context) (int64, error) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	var count int64
	for _, known := range s.store.known {
		if known.Status == wdk.ProvenTxStatusReorg {
			count++
		}
	}
	return count, nil
}

// addReorgedRows adds n completed wallet rows whose known rows are in status
// reorg, each spending an unspent coin and seen by no source, and returns
// their txids in txid order.
func (h *reconcileHarness) addReorgedRows(n, seed int) []string {
	var txs []*transaction.Transaction
	for i := 0; i < n; i++ {
		coin := randomOutpoint(seed + i)
		h.spends.unspent(coin.key())
		txs = append(txs, h.spendTx(coin))
	}
	sort.Slice(txs, func(i, j int) bool { return txs[i].TxID().String() < txs[j].TxID().String() })
	txids := make([]string, 0, n)
	for _, tx := range txs {
		txid := tx.TxID().String()
		h.addReorged(tx.Bytes(), txid, wdk.TxStatusCompleted)
		h.ev.set(txid, arcNotFound(), wocNotFound())
		txids = append(txids, txid)
	}
	return txids
}

// TestReorgPassRestartsWhenARowLeavesByAnotherRoute: a reorg pass pages by
// offset; a row it already passed leaves status reorg by another route, so
// the next page skips a row. The pass ends unsettled and the next one starts
// at once from the first row, and examines the skipped row.
func TestReorgPassRestartsWhenARowLeavesByAnotherRoute(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	h.r.reorgStore = harnessReorgStore{h.store}
	h.cycle()
	rows := h.addReorgedRows(3, 70)
	h.ev.set(rows[1], sourceFault(spv.BEEFSourceARC, "unavailable"), wocNotFound())
	h.r.reorgNext = time.Time{} // the reorg pass is due
	if out := h.cycle(); out.counts.ReorgExamined != 1 || out.reorg == nil || !out.reorg.started {
		t.Fatalf("the pass did not start: %+v", out.counts)
	}
	h.store.mu.Lock()
	h.store.known[rows[0]].Status = wdk.ProvenTxStatusCompleted // an external update
	h.store.mu.Unlock()
	if out := h.cycle(); out.counts.ReorgExamined != 1 {
		t.Fatalf("second page: %+v", out.counts)
	}
	out := h.cycle()
	if out.reorg == nil || !out.reorg.ended || !out.reorg.endedDirty || h.r.Snapshot().Settled {
		t.Fatalf("the pass that skipped a row ended settled: %+v", out.reorg)
	}
	if cursor, err := readReorgCursor(context.Background(), h.store); err != nil || !cursor.Due {
		t.Fatalf("the next pass is not due at once: %+v, %v", cursor, err)
	}
	for i := 0; i < 3; i++ {
		h.cycle()
	}
	if snap := h.r.Snapshot(); snap.ReorgUnsettled != 1 || snap.Settled {
		t.Fatalf("the restarted pass did not examine the skipped row: %+v", snap)
	}
}

// TestReorgPassOwnVerdictsDoNotRestartIt: rows the pass's own verdicts move
// out of status reorg are counted, so the pass ends settled.
func TestReorgPassOwnVerdictsDoNotRestartIt(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	h.r.reorgStore = harnessReorgStore{h.store}
	h.cycle()
	coin := randomOutpoint(80)
	T := h.spendTx(coin)
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, true)
	h.addReorged(T.Bytes(), T.TxID().String(), wdk.TxStatusCompleted)
	h.addReorgedRows(2, 81)
	h.r.reorgNext = time.Time{}
	var failed int
	var out cycleOutcome
	for i := 0; i < 6 && (out.reorg == nil || !out.reorg.ended); i++ {
		out = h.cycle()
		failed += out.counts.FailedConflict
	}
	if failed != 1 || out.reorg == nil || !out.reorg.ended || !out.reorg.endedDirty {
		t.Fatalf("the pass did not fail T and end: %d failed, %+v", failed, out.reorg)
	}
	if cursor, err := readReorgCursor(context.Background(), h.store); err != nil || cursor.Due {
		t.Fatalf("the pass's own verdict restarted it: %+v, %v", cursor, err)
	}
}
