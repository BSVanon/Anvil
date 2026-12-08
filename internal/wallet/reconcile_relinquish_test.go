package wallet

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// mineAs gives tx itself a proof that checks against the local headers at
// depth confirmations below the tip, served by the fake evidence.
func (h *reconcileHarness) mineAs(tx *transaction.Transaction, depth int) string {
	h.t.Helper()
	beef, _ := mineAt(h.t, h.svc, tx)
	for i := 1; i < depth; i++ {
		addStatusHeader(h.t, h.svc, &chainhash.Hash{byte(i), 0xfd})
	}
	txid := tx.TxID().String()
	h.ev.mu.Lock()
	h.ev.beef[txid] = beef
	h.ev.mu.Unlock()
	return txid
}

// addFailed adds tx as a wallet transaction the toolbox failed by itself:
// no dead record, its known row invalid.
func (h *reconcileHarness) addFailed(tx *transaction.Transaction) string {
	txid := h.addPending(tx, wdk.TxStatusUnproven)
	h.failByToolbox(txid)
	return txid
}

// kvWithPrefix copies the stored key-value entries under prefix.
func (h *reconcileHarness) kvWithPrefix(prefix string) map[string]string {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	out := map[string]string{}
	for key, value := range h.store.kv {
		if strings.HasPrefix(key, prefix) {
			out[key] = string(value)
		}
	}
	return out
}

func (h *reconcileHarness) calls() []fakeRelinquish {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	return append([]fakeRelinquish(nil), h.store.outs.calls...)
}

// TestReconcileDeadVerdictRelinquishesItsOutputs: once T's failure lands,
// its listed outputs leave funding in the same cycle (the fast path), each
// through one relinquishOutput call naming its basket; an output that is
// neither linked to a basket nor fundable is not touched.
func TestReconcileDeadVerdictRelinquishesItsOutputs(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(1)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	change := h.addOutput(T, 0, "default", true)
	unlinked := h.addOutput(T, 1, "default", false) // linked to its basket, no fundable row
	h.addOutput(T, 2, "", false)                    // neither: not listed
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)

	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusFailed || out.counts.FailedConflict != 1 {
		t.Fatalf("status=%s counts=%+v", h.store.status(T), out.counts)
	}
	if out.counts.Relinquished != 2 || out.counts.RelinquishWaiting != 0 || h.listed(change) || h.listed(unlinked) {
		t.Fatalf("counts=%+v listed=%v,%v", out.counts, h.listed(change), h.listed(unlinked))
	}
	calls := h.calls()
	if len(calls) != 2 {
		t.Fatalf("relinquish calls %+v, want one per listed output", calls)
	}
	for _, call := range calls {
		if call.txid != T || call.basket != "default" || call.vout > 1 {
			t.Fatalf("relinquish call %+v", call)
		}
	}
}

// TestReconcileFastPathNeedsTheFailedRow: a failure the toolbox reports as
// landed while T's wallet row does not read back failed releases nothing.
func TestReconcileFastPathNeedsTheFailedRow(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(2)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	change := h.addOutput(T, 0, "default", true)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	h.store.update = func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
		return true, []wdk.TxSynchronizedStatus{{TxID: ev.TxID, Status: wdk.ProvenTxStatusDoubleSpend}}, nil
	}
	out := h.cycle()
	if out.counts.FailedConflict != 1 || h.store.status(T) != wdk.TxStatusUnproven {
		t.Fatalf("status=%s counts=%+v", h.store.status(T), out.counts)
	}
	if h.relinquishCalls() != 0 || !h.listed(change) || out.counts.Relinquished != 0 {
		t.Fatalf("an output of a row that is not failed was released: calls=%d counts=%+v", h.relinquishCalls(), out.counts)
	}
}

// TestReconcileReservedOutputWaits pins the reserved-row rule: an output an
// action in flight has reserved is never touched, is counted waiting and
// keeps the wallet unsettled; once the action lets it go, a later cycle
// relinquishes it and the wallet settles.
func TestReconcileReservedOutputWaits(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(3)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	change := h.addOutput(T, 0, "default", true)
	h.reserve(change, 7)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)

	for i := 0; i < 3; i++ {
		out := h.cycle()
		if out.counts.Relinquished != 0 || out.counts.RelinquishWaiting == 0 {
			t.Fatalf("cycle %d counts %+v", i, out.counts)
		}
	}
	if h.store.status(T) != wdk.TxStatusFailed || h.relinquishCalls() != 0 || !h.listed(change) {
		t.Fatalf("status=%s calls=%d listed=%v", h.store.status(T), h.relinquishCalls(), h.listed(change))
	}
	if snap := h.r.Snapshot(); snap.Settled || !snap.RepairActive() || snap.BackfillUnsettled != 1 {
		t.Fatalf("a reserved dead output keeps the wallet unsettled: %+v", snap)
	}

	h.reserve(change, 0)
	out := h.cycle()
	if out.counts.Relinquished != 1 || h.relinquishCalls() != 1 || h.listed(change) {
		t.Fatalf("counts=%+v calls=%d listed=%v", out.counts, h.relinquishCalls(), h.listed(change))
	}
	for i := 0; i < 4 && !h.r.Snapshot().Settled; i++ {
		h.cycle()
	}
	if snap := h.r.Snapshot(); !snap.Settled || snap.RepairActive() {
		t.Fatalf("snapshot %+v", snap)
	}
}

// TestReconcileRelinquishCountsOnlyARowSeenGone: an action reserves the row
// between the read and the call, so the toolbox unlinks the output but
// keeps its fundable row. That is waiting, not relinquished; once the
// action lets it go, the output (now in no basket) is released by a call
// for any basket.
func TestReconcileRelinquishCountsOnlyARowSeenGone(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(4)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	change := h.addOutput(T, 0, "default", true)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	by := uint(9)
	h.store.outs.relinquishErr = func(string, uint32) error {
		h.store.outs.utxos[change].ReservedByID = &by // the store's lock is held
		return nil
	}
	out := h.cycle()
	if out.counts.Relinquished != 0 || out.counts.RelinquishWaiting == 0 || !h.listed(change) {
		t.Fatalf("counts=%+v listed=%v", out.counts, h.listed(change))
	}

	h.store.mu.Lock()
	h.store.outs.relinquishErr = nil
	h.store.mu.Unlock()
	h.reserve(change, 0)
	out = h.cycle()
	calls := h.calls()
	if out.counts.Relinquished != 1 || h.listed(change) || calls[len(calls)-1].basket != "" {
		t.Fatalf("counts=%+v listed=%v calls=%+v", out.counts, h.listed(change), calls)
	}
}

// TestReconcileRelinquishTakesTheVerdictBudget: releases share the cycle's
// verdict budget with the verdicts; what one cycle cannot take, the backfill
// finishes on the next.
func TestReconcileRelinquishTakesTheVerdictBudget(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Verdicts: 3})
	coin := randomOutpoint(5)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	var outputs []uint
	for vout := uint32(0); vout < 5; vout++ {
		outputs = append(outputs, h.addOutput(T, vout, "default", true))
	}
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)

	out := h.cycle()
	if out.counts.FailedConflict != 1 || out.counts.Relinquished != 2 || h.relinquishCalls() != 2 {
		t.Fatalf("one verdict and two releases fit a budget of three: counts=%+v calls=%d", out.counts, h.relinquishCalls())
	}
	out = h.cycle()
	if out.counts.Relinquished != 3 || h.relinquishCalls() != 5 {
		t.Fatalf("counts=%+v calls=%d", out.counts, h.relinquishCalls())
	}
	for _, id := range outputs {
		if h.listed(id) {
			t.Fatalf("output %d still listed", id)
		}
	}
}

// TestReconcileCrashBeforeRelinquishIsFinishedByBackfill: the toolbox
// applies T's failure, then the process dies before T's outputs are
// released. A fresh reconciler over the same storage releases them from the
// backfill, without a second failure and without the dead-transaction
// handler.
func TestReconcileCrashBeforeRelinquishIsFinishedByBackfill(t *testing.T) {
	cfg := ReconcileConfig{}
	h := newReconcileHarness(t, cfg)
	coin := randomOutpoint(6)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	change := h.addOutput(T, 0, "default", true)
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, true)
	var told atomic.Int32
	h.r.setDeadHandler(func(context.Context, string, DeadTxRecord) { told.Add(1) })
	h.store.update = func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
		h.store.known[ev.TxID].Status = wdk.ProvenTxStatusDoubleSpend // the store's lock is held
		for _, row := range h.store.rows {
			if row.TxID != nil && *row.TxID == ev.TxID {
				row.Status = wdk.TxStatusFailed
			}
		}
		h.store.scope = nil
		panic("process died")
	}
	h.store.outs.relinquishErr = func(string, uint32) error { return errors.New("process died") }
	h.cycle()
	if h.store.status(T) != wdk.TxStatusFailed || !h.listed(change) || told.Load() != 0 {
		t.Fatalf("status=%s listed=%v told=%d", h.store.status(T), h.listed(change), told.Load())
	}

	h.store.mu.Lock()
	h.store.update, h.store.outs.relinquishErr = nil, nil
	h.store.mu.Unlock()
	h.reopen(cfg)
	h.r.setDeadHandler(func(context.Context, string, DeadTxRecord) { told.Add(1) })
	out := h.cycle()
	if out.counts.Relinquished != 1 || h.listed(change) || told.Load() != 0 {
		t.Fatalf("counts=%+v listed=%v told=%d", out.counts, h.listed(change), told.Load())
	}
	if n := h.store.eventsFor(T, reconcileStatusDoubleSpend); n != 1 {
		t.Fatalf("failure events = %d, want the one before the crash", n)
	}
	record, err := readDeadRecord(context.Background(), h.store, T)
	if err != nil || record == nil || record.Root != X || record.Backfill {
		t.Fatalf("record %+v, %v", record, err)
	}
}

// TestReconcileRelinquishIsIdempotent: once a dead T's outputs are gone and
// a failed U's are released by the backfill, further full passes make no
// relinquish call, write no record and send no status update.
func TestReconcileRelinquishIsIdempotent(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coinT, coinU := randomOutpoint(7), randomOutpoint(8)
	T := h.addPending(h.spendTx(coinT), wdk.TxStatusUnproven)
	U := h.addFailed(h.spendTx(coinU))
	h.addOutput(T, 0, "default", true)
	h.addOutput(U, 0, "default", true)
	X := h.mineConflict(6)
	h.spends.spentBy(coinT.key(), X, true)
	h.spends.spentBy(coinU.key(), X, true)
	for i := 0; i < 6 && !h.r.Snapshot().Settled; i++ {
		h.cycle()
	}
	if !h.r.Snapshot().Settled || h.relinquishCalls() != 2 {
		t.Fatalf("snapshot %+v calls=%d", h.r.Snapshot(), h.relinquishCalls())
	}
	records, events := h.kvWithPrefix(reconcileDeadPrefix), len(h.store.events)
	if len(records) != 2 {
		t.Fatalf("records %v", records)
	}
	for i := 0; i < 3; i++ {
		out := h.cycle()
		if out.counts.Relinquished+out.counts.RelinquishWaiting+out.counts.BackfillProven != 0 {
			t.Fatalf("pass %d counts %+v", i, out.counts)
		}
	}
	after := h.kvWithPrefix(reconcileDeadPrefix)
	if h.relinquishCalls() != 2 || len(h.store.events) != events || len(after) != len(records) {
		t.Fatalf("calls=%d events=%d records=%v", h.relinquishCalls(), len(h.store.events), after)
	}
	for key, value := range records {
		if after[key] != value {
			t.Fatalf("record %s rewritten: %s -> %s", key, value, after[key])
		}
	}
	if !h.r.Snapshot().Settled {
		t.Fatalf("snapshot %+v", h.r.Snapshot())
	}
}
