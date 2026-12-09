package wallet

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// provenFaultOnce fails the catch-up's next stored-proof read once.
type provenFaultOnce struct {
	reorgStore
	fail bool
}

func (s *provenFaultOnce) ProvenPage(ctx context.Context, from, to uint32, offset, limit int) ([]*entity.KnownTx, error) {
	if s.fail {
		s.fail = false
		return nil, errors.New("read fault")
	}
	return s.reorgStore.ProvenPage(ctx, from, to, offset, limit)
}

// pendingCountFaultOnce fails the pending pass's next count read once: the
// cycle fails after its reorg step ran.
type pendingCountFaultOnce struct {
	reconcileStore
	fail bool
}

func (s *pendingCountFaultOnce) PendingCount(ctx context.Context) (int64, error) {
	if s.fail {
		s.fail = false
		return 0, errors.New("pending fault")
	}
	return s.reconcileStore.PendingCount(ctx)
}

// TestReorgCatchUpFaultAfterHandoffLeavesWalletUnsettled: the feed hands a
// reorg to the toolbox, then the catch-up's read fails the cycle. The reorg
// pass has not examined G yet, so the wallet is not settled, and the next
// cycle runs the pass at once.
func TestReorgCatchUpFaultAfterHandoffLeavesWalletUnsettled(t *testing.T) {
	w := newReorgWallet(t, true)
	if snap := w.cycle(t); !snap.Settled {
		t.Fatalf("not settled first: %+v", snap)
	}
	fs := &provenFaultOnce{reorgStore: w.rs}
	w.r.reorgStore = fs
	w.ev.set(w.G, sourceFault(spv.BEEFSourceARC, "unavailable"), wocNotFound())
	w.r.queueReorg(w.reorg(t, threeRoots()...))
	fs.fail = true
	if _, failed := w.r.cycle(context.Background()); !failed {
		t.Fatal("expected a failed cycle")
	}
	if known := w.known(t); known.Status != wdk.ProvenTxStatusReorg {
		t.Fatalf("G %s", known.Status)
	}
	if snap := w.r.Snapshot(); snap.Settled {
		t.Fatal("settled right after a failed cycle that handed a reorg over")
	}
	cursor, err := readReorgCursor(context.Background(), w.r.store)
	if err != nil || !cursor.Due {
		t.Fatalf("the handed-over reorg is not marked durably: %+v, %v", cursor, err)
	}
	snap := w.cycle(t)
	if snap.Settled || !snap.RepairActive() || snap.Cycle.ReorgExamined != 1 {
		t.Fatalf("settled=%v repair=%v examined=%d: reorged G (probe fault) was never examined",
			snap.Settled, snap.RepairActive(), snap.Cycle.ReorgExamined)
	}
}

// TestReorgPendingFaultAfterReorgPassLeavesWalletUnsettled: the reorg pass
// runs and leaves G unsettled, then the pending pass fails the cycle, so the
// pass's outcome is dropped. The wallet is not settled, and the next cycle
// runs the pass again.
func TestReorgPendingFaultAfterReorgPassLeavesWalletUnsettled(t *testing.T) {
	w := newReorgWallet(t, true)
	if snap := w.cycle(t); !snap.Settled {
		t.Fatalf("not settled first: %+v", snap)
	}
	fp := &pendingCountFaultOnce{reconcileStore: w.r.store}
	w.r.store = fp
	w.ev.set(w.G, sourceFault(spv.BEEFSourceARC, "unavailable"), wocNotFound())
	w.r.queueReorg(w.reorg(t, threeRoots()...))
	fp.fail = true
	if _, failed := w.r.cycle(context.Background()); !failed {
		t.Fatal("expected a failed cycle")
	}
	if snap := w.r.Snapshot(); snap.Settled {
		t.Fatal("settled right after a failed cycle whose reorg pass ran")
	}
	snap := w.cycle(t)
	if snap.Settled || !snap.RepairActive() || snap.Cycle.ReorgExamined != 1 {
		t.Fatalf("settled=%v repair=%v examined=%d G=%s: a dropped reorg pass left the wallet settled",
			snap.Settled, snap.RepairActive(), snap.Cycle.ReorgExamined, w.known(t).Status)
	}
}

// TestReorgRestartBetweenHandoffAndPassRunsThePass: the feed hands a reorg
// to the toolbox and the cycle fails before the reorg pass; the process then
// restarts. The handover is marked on the reorg pass's cursor, so the new
// process runs the pass from the first row though none is due by its clock,
// and hands nothing over again.
func TestReorgRestartBetweenHandoffAndPassRunsThePass(t *testing.T) {
	w := newReorgWallet(t, true)
	fs := &provenFaultOnce{reorgStore: w.rs}
	w.r.reorgStore = fs
	w.ev.set(w.G, sourceFault(spv.BEEFSourceARC, "unavailable"), wocNotFound())
	w.r.queueReorg(w.reorg(t, threeRoots()...))
	fs.fail = true
	if _, failed := w.r.cycle(context.Background()); !failed {
		t.Fatal("expected a failed cycle")
	}
	if known := w.known(t); known.Status != wdk.ProvenTxStatusReorg {
		t.Fatalf("G %s", known.Status)
	}

	w.r = newReconciler(w.nw.reconcileStore(), w.nw.services, w.spends,
		ReconcileConfig{MinAge: time.Nanosecond}, w.nw.reconcile.lines, w.nw.logger)
	w.r.pace = 0
	w.r.reorgStore = w.rs
	w.r.reorgNext = w.r.now().Add(time.Hour) // only the cursor's mark can start a pass
	w.rs.reset()
	snap := w.cycle(t)
	if snap.Cycle.ReorgExamined != 1 || snap.Settled || snap.Cycle.ReorgBlocks != 0 {
		t.Fatalf("examined=%d settled=%v blocks=%d: the restarted process did not run the reorg pass",
			snap.Cycle.ReorgExamined, snap.Settled, snap.Cycle.ReorgBlocks)
	}
	for _, call := range w.rs.calls() {
		if strings.HasPrefix(call, "handle:") {
			t.Fatalf("the reorg was handed over again: %v", w.rs.calls())
		}
	}
	if cursor, err := readReorgCursor(context.Background(), w.r.store); err != nil || cursor.Due {
		t.Fatalf("the mark outlived the pass it started: %+v, %v", cursor, err)
	}
}

// TestReorgRefusedCatchUpInAFailedCycleLeavesWalletUnsettled: a catch-up
// that refuses too many orphaned blocks, in a cycle the pending pass then
// fails, leaves the wallet unsettled at once.
func TestReorgRefusedCatchUpInAFailedCycleLeavesWalletUnsettled(t *testing.T) {
	w := newReorgWallet(t, true)
	if snap := w.cycle(t); !snap.Settled {
		t.Fatalf("not settled first: %+v", snap)
	}
	ctx := context.Background()
	if err := writeReorgCheck(ctx, w.nw.reconcileStore(), reorgCheck{Height: w.nw.services.headerStore.Tip()}); err != nil {
		t.Fatal(err)
	}
	w.r.reorgStore = newOrphanStore(w, reorgOrphanMax+1)
	fp := &pendingCountFaultOnce{reconcileStore: w.r.store, fail: true}
	w.r.store = fp
	if _, failed := w.r.cycle(ctx); !failed {
		t.Fatal("expected a failed cycle")
	}
	if snap := w.r.Snapshot(); snap.Settled || snap.Cycle.ReorgRefused != 1 {
		t.Fatalf("settled=%v refused=%d after a failed cycle that refused a reorg", snap.Settled, snap.Cycle.ReorgRefused)
	}
}

// cycleOrFail runs one cycle through the loop's own fault containment and
// publishes it, failed or not.
func (h *reconcileHarness) cycleOrFail() (cycleOutcome, error) {
	outcome, err := h.r.safeCycle(context.Background())
	h.r.publish(outcome, err)
	return outcome, err
}

// TestReorgFailedCycleMidPassCannotSettleThePass: a reorg pass spans cycles;
// a middle cycle examines a row the pass cannot settle and then fails, so
// that row's outcome is dropped. The pass, when it ends, does not settle.
func TestReorgFailedCycleMidPassCannotSettleThePass(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	h.r.reorgStore = harnessReorgStore{h.store}
	h.cycle()
	if !h.r.Snapshot().Settled {
		t.Fatalf("not settled first: %+v", h.r.Snapshot())
	}
	var txs []*transaction.Transaction
	for i := 0; i < 3; i++ {
		coin := randomOutpoint(60 + i)
		h.spends.unspent(coin.key())
		txs = append(txs, h.spendTx(coin))
	}
	sort.Slice(txs, func(i, j int) bool { return txs[i].TxID().String() < txs[j].TxID().String() })
	for i, tx := range txs {
		txid := tx.TxID().String()
		h.addReorged(tx.Bytes(), txid, wdk.TxStatusCompleted)
		h.ev.set(txid, arcNotFound(), wocNotFound())
		if i == 1 {
			h.ev.set(txid, sourceFault(spv.BEEFSourceARC, "unavailable"), wocNotFound())
		}
	}
	h.r.reorgNext = time.Time{} // the reorg pass is due
	if out, err := h.cycleOrFail(); err != nil || out.reorg == nil || !out.reorg.started || out.counts.ReorgExamined != 1 {
		t.Fatalf("the pass did not start on the first row: %v", err)
	}
	fp := &pendingCountFaultOnce{reconcileStore: h.store, fail: true}
	h.r.store = fp
	if _, err := h.cycleOrFail(); err == nil {
		t.Fatal("expected a failed cycle")
	}
	h.r.store = h.store
	for i := 0; i < 2; i++ {
		if _, err := h.cycleOrFail(); err != nil {
			t.Fatal(err)
		}
	}
	snap := h.r.Snapshot()
	if snap.Settled || snap.ReorgUnsettled != 0 {
		t.Fatalf("settled=%v reorg_unsettled=%d: the pass settled on a dropped row", snap.Settled, snap.ReorgUnsettled)
	}
}

// TestReorgPassIsDueAnIntervalAfterItsPublishedEnd: a reorg pass that ends
// in a published cycle is next due an interval later, not in the next cycle.
func TestReorgPassIsDueAnIntervalAfterItsPublishedEnd(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	h.r.reorgStore = harnessReorgStore{h.store}
	start := time.Now()
	h.r.now = func() time.Time { return start }
	if out := h.cycle(); out.reorg == nil || !out.reorg.ended {
		t.Fatal("no reorg pass ran and ended")
	}
	if want := start.Add(h.r.cfg.Interval); !h.r.reorgNext.Equal(want) {
		t.Fatalf("next pass due %v, want %v", h.r.reorgNext, want)
	}
	if out := h.cycle(); out.reorg != nil {
		t.Fatal("a reorg pass ran again before its interval")
	}
	h.r.now = func() time.Time { return start.Add(h.r.cfg.Interval) }
	if out := h.cycle(); out.reorg == nil {
		t.Fatal("no reorg pass once its interval passed")
	}
}

// TestReorgFailedCycleThatStartsAPassClearsTheLastSettledPass: the last
// reorg pass settled; a cycle starts a new pass that spans cycles and then
// fails. The new pass continues mid-way in the next cycle, and the wallet
// does not settle on the last pass's state.
func TestReorgFailedCycleThatStartsAPassClearsTheLastSettledPass(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	h.r.reorgStore = harnessReorgStore{h.store}
	h.cycle()
	if !h.r.Snapshot().Settled {
		t.Fatalf("not settled first: %+v", h.r.Snapshot())
	}
	h.addReorgedRows(3, 64)
	h.r.reorgNext = time.Time{} // the reorg pass is due
	h.r.store = &pendingCountFaultOnce{reconcileStore: h.store, fail: true}
	if _, err := h.cycleOrFail(); err == nil {
		t.Fatal("expected a failed cycle")
	}
	h.r.store = h.store
	out, err := h.cycleOrFail()
	if err != nil || out.reorg == nil || out.reorg.started || out.reorg.ended {
		t.Fatalf("the new pass did not continue mid-way: %v %+v", err, out.reorg)
	}
	if h.r.Snapshot().Settled {
		t.Fatal("settled mid-way through a pass whose first rows were dropped")
	}
}
