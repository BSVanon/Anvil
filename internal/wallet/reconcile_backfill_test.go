package wallet

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReconcileBackfillProvesAFailedTDead: a T the toolbox failed by itself,
// with no record, whose input is spent by X six deep, gets a dead record
// marked as the backfill's, and its listed output is released. The backfill
// sends the toolbox no status update.
func TestReconcileBackfillProvesAFailedTDead(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(20)
	T := h.addFailed(h.spendTx(coin))
	change := h.addOutput(T, 0, "default", true)
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, true)

	out := h.cycle()
	if out.counts.BackfillProven != 1 || out.counts.Relinquished != 1 || out.counts.BackfillExamined != 1 || h.listed(change) {
		t.Fatalf("counts=%+v listed=%v", out.counts, h.listed(change))
	}
	record, err := readDeadRecord(context.Background(), h.store, T)
	if err != nil || record == nil || !record.Backfill || record.Root != X || record.Depth != 6 || record.Ancestor != "" {
		t.Fatalf("record %+v, %v", record, err)
	}
	if len(h.store.events) != 0 || h.store.status(T) != wdk.TxStatusFailed {
		t.Fatalf("events=%d status=%s", len(h.store.events), h.store.status(T))
	}
	if snap := h.r.Snapshot(); snap.Settled {
		t.Fatalf("a pass that wrote a record does not settle: %+v", snap)
	}
}

// TestReconcileBackfillNeedsADeadProof is T-2.3: a failed T with no record
// whose evidence does not prove it dead (inputs unspent, a spend fault, a
// conflict one confirmation short, a probe fault next to a deep conflict,
// or a conflict whose proof cannot be read) gets no record and keeps every
// output listed.
func TestReconcileBackfillNeedsADeadProof(t *testing.T) {
	cases := map[string]func(h *reconcileHarness, T string, coin outpoint){
		"inputs unspent": func(h *reconcileHarness, T string, coin outpoint) { h.spends.unspent(coin.key()) },
		"spend unknown":  func(h *reconcileHarness, T string, coin outpoint) {},
		"shallow conflict": func(h *reconcileHarness, T string, coin outpoint) {
			h.spends.spentBy(coin.key(), h.mineConflict(5), true)
		},
		"probe fault": func(h *reconcileHarness, T string, coin outpoint) {
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			h.ev.set(T, sourceFault(spv.BEEFSourceARC, "down"), sourceFault(spv.BEEFSourceWoC, "down"))
		},
		"conflict proof unreadable": func(h *reconcileHarness, T string, coin outpoint) {
			h.spends.spentBy(coin.key(), randomOutpoint(99).txid, true)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{ConflictDepth: 6})
			coin := randomOutpoint(21)
			T := h.addFailed(h.spendTx(coin))
			change := h.addOutput(T, 0, "default", true)
			setup(h, T, coin)
			out := h.cycle()
			if out.counts.FailedUnproven != 1 || out.counts.BackfillProven != 0 || out.counts.Relinquished != 0 {
				t.Fatalf("counts %+v", out.counts)
			}
			if record, err := readDeadRecord(context.Background(), h.store, T); record != nil || err != nil {
				t.Fatalf("record %+v, %v", record, err)
			}
			if h.relinquishCalls() != 0 || !h.listed(change) || len(h.store.events) != 0 {
				t.Fatalf("calls=%d listed=%v events=%d", h.relinquishCalls(), h.listed(change), len(h.store.events))
			}
		})
	}
}

// TestReconcileBackfillNeverReleasesALiveT: a failed T that is mined (a
// stored proof, a stored path, or a proof the probe fetches), seen, or spent
// by itself is counted failed_live and keeps its outputs, even next to a
// deep conflict and even with a dead record.
func TestReconcileBackfillNeverReleasesALiveT(t *testing.T) {
	record := func(h *reconcileHarness, T string) {
		h.t.Helper()
		if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: h.mineConflict(6), Depth: 6}); err != nil {
			h.t.Fatal(err)
		}
	}
	mined := func(h *reconcileHarness) (*minedFixture, uint32) {
		fx := provenFixture(h.t, h.svc, 777, h.svc.headerStore.Tip()+1)
		root, err := fx.path.ComputeRoot(fx.tx.TxID())
		if err != nil {
			h.t.Fatal(err)
		}
		return fx, addStatusHeader(h.t, h.svc, root)
	}
	cases := map[string]func(h *reconcileHarness) (T string, hasRecord bool){
		"stored proof": func(h *reconcileHarness) (string, bool) {
			fx, _ := mined(h)
			storeStatusBEEF(h.t, h.svc, fx.beef)
			return h.addFailed(fx.tx), false
		},
		"stored path": func(h *reconcileHarness) (string, bool) {
			T := h.addFailed(h.spendTx(randomOutpoint(22)))
			h.store.mu.Lock()
			h.store.known[T].MerklePath = []byte{1}
			h.store.mu.Unlock()
			return T, false
		},
		"seen next to a deep conflict": func(h *reconcileHarness) (string, bool) {
			coin := randomOutpoint(23)
			T := h.addFailed(h.spendTx(coin))
			h.spends.spentBy(coin.key(), h.mineConflict(6), true)
			h.ev.set(T, arcNotFound(), wocSaw())
			return T, false
		},
		"spent by itself next to a deep conflict": func(h *reconcileHarness) (string, bool) {
			own, other := randomOutpoint(24), randomOutpoint(25)
			T := h.addFailed(h.spendTx(own, other))
			h.spends.spentBy(own.key(), T, true)
			h.spends.spentBy(other.key(), h.mineConflict(6), true)
			return T, false
		},
		"recorded, then seen": func(h *reconcileHarness) (string, bool) {
			T := h.addFailed(h.spendTx(randomOutpoint(26)))
			record(h, T)
			h.ev.set(T, arcNotFound(), wocSaw())
			return T, true
		},
		"recorded, then mined by the probe": func(h *reconcileHarness) (string, bool) {
			fx, height := mined(h)
			T := h.addFailed(fx.tx)
			record(h, T)
			h.ev.mu.Lock()
			h.ev.beef[T] = fx.beef
			h.ev.mu.Unlock()
			h.ev.set(T, arcMinedAt(height), wocNotFound())
			return T, true
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			T, hasRecord := setup(h)
			change := h.addOutput(T, 0, "default", true)
			out := h.cycle()
			if out.counts.FailedLive != 1 || out.counts.BackfillProven != 0 || out.counts.Relinquished != 0 {
				t.Fatalf("counts %+v", out.counts)
			}
			if h.relinquishCalls() != 0 || !h.listed(change) || len(h.store.events) != 0 {
				t.Fatalf("calls=%d listed=%v events=%d", h.relinquishCalls(), h.listed(change), len(h.store.events))
			}
			if record, err := readDeadRecord(context.Background(), h.store, T); err != nil || (record != nil) != hasRecord {
				t.Fatalf("record %+v, %v", record, err)
			}
			// Held: the next cycle spends no lookup on it.
			if out := h.cycle(); out.counts.FailedLive != 1 || out.counts.Lookups != 0 {
				t.Fatalf("second cycle counts %+v", out.counts)
			}
		})
	}
}

// TestReconcileBackfillRecordResolvesWaitingChild is R-G: P was failed by
// the toolbox with no record and C spends P's output. C waits, counted
// waiting_failed_parent, and is never failed for P's status alone. The
// backfill proves P dead and writes its record, and C then fails as a dead
// descendant of P on the next pending pass.
func TestReconcileBackfillRecordResolvesWaitingChild(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(27)
	P := h.addFailed(h.spendTx(coin))
	C := h.addPending(h.spendTx(outpoint{txid: P}), wdk.TxStatusUnproven)
	h.spentBy(h.addOutput(P, 0, "", false), h.rowID(C))
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, true)

	out := h.cycle()
	if out.counts.WaitingFailedParent != 1 || out.counts.BackfillProven != 1 || h.store.status(C) != wdk.TxStatusUnproven {
		t.Fatalf("counts=%+v C=%s", out.counts, h.store.status(C))
	}
	if record, err := readDeadRecord(context.Background(), h.store, P); err != nil || record == nil || !record.Backfill || record.Root != X {
		t.Fatalf("P record %+v, %v", record, err)
	}
	out = h.cycle()
	if out.counts.FailedAncestry != 1 || h.store.status(C) != wdk.TxStatusFailed {
		t.Fatalf("counts=%+v C=%s", out.counts, h.store.status(C))
	}
	record, err := readDeadRecord(context.Background(), h.store, C)
	if err != nil || record == nil || record.Ancestor != P || record.Root != X || record.Backfill {
		t.Fatalf("C record %+v, %v", record, err)
	}
	if h.store.eventsFor(P, reconcileStatusDoubleSpend) != 0 || h.store.eventsFor(C, reconcileStatusDoubleSpend) != 1 {
		t.Fatalf("events %+v", h.store.events)
	}
}

// TestReconcileUnprovableFailedParentKeepsChildWaiting is the other half of
// R-G: P's inputs are unspent, so nothing proves it dead. C stays pending,
// counted waiting_failed_parent, the wallet settles, and nothing is sent.
func TestReconcileUnprovableFailedParentKeepsChildWaiting(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(28)
	P := h.addFailed(h.spendTx(coin))
	C := h.addPending(h.spendTx(outpoint{txid: P}), wdk.TxStatusUnproven)
	h.spentBy(h.addOutput(P, 0, "", false), h.rowID(C))
	h.spends.unspent(coin.key())
	for i := 0; i < 3; i++ {
		out := h.cycle()
		if out.counts.WaitingFailedParent != 1 || h.store.status(C) != wdk.TxStatusUnproven {
			t.Fatalf("cycle %d counts=%+v C=%s", i, out.counts, h.store.status(C))
		}
	}
	if snap := h.r.Snapshot(); !snap.Settled || snap.Totals.FailedUnproven == 0 {
		t.Fatalf("snapshot %+v", snap)
	}
	if len(h.store.events) != 0 || len(h.kvWithPrefix(reconcileDeadPrefix)) != 0 {
		t.Fatalf("events=%d records=%v", len(h.store.events), h.kvWithPrefix(reconcileDeadPrefix))
	}
}

// twinOf is tx re-signed: the same inputs and outputs, another unlocking
// script, so another txid.
func twinOf(t *testing.T, tx *transaction.Transaction) *transaction.Transaction {
	t.Helper()
	twin, err := transaction.NewTransactionFromBytes(tx.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range twin.Inputs {
		input.UnlockingScript = &script.Script{0x51}
	}
	return twin
}

// TestReconcileMalleatedTwinIsLeftAlone is R-L on the pending pass: X six
// deep spends T's input and pays T's outputs in order, so T is not failed
// and its output stays listed, counted malleated. An X that differs in one
// output is a real conflict: T fails and its output is released.
func TestReconcileMalleatedTwinIsLeftAlone(t *testing.T) {
	for _, twin := range []bool{true, false} {
		name := map[bool]string{true: "twin", false: "differs in an output"}[twin]
		t.Run(name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			coin := randomOutpoint(29)
			tx := h.spendTx(coin)
			T := h.addPending(tx, wdk.TxStatusUnproven)
			change := h.addOutput(T, 0, "default", true)
			x := twinOf(t, tx)
			if !twin {
				x.Outputs[0].Satoshis++
			}
			h.spends.spentBy(coin.key(), h.mineAs(x, 6), true)
			out := h.cycle()
			if twin {
				if out.counts.Malleated != 1 || h.store.status(T) != wdk.TxStatusUnproven || !h.listed(change) ||
					len(h.store.events) != 0 || h.relinquishCalls() != 0 {
					t.Fatalf("counts=%+v T=%s listed=%v", out.counts, h.store.status(T), h.listed(change))
				}
				if snap := h.r.Snapshot(); !snap.Settled {
					t.Fatalf("a malleated twin is settled, report-only: %+v", snap)
				}
				return
			}
			if out.counts.Malleated != 0 || h.store.status(T) != wdk.TxStatusFailed || h.listed(change) {
				t.Fatalf("counts=%+v T=%s listed=%v", out.counts, h.store.status(T), h.listed(change))
			}
		})
	}
}

// TestReconcileBackfillLeavesAMalleatedTwin is R-L on the backfill: a failed
// T whose conflict is its twin gets no record and keeps its output, whether
// it had no record or one naming the twin.
func TestReconcileBackfillLeavesAMalleatedTwin(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		name := map[bool]string{false: "no record", true: "recorded"}[recorded]
		t.Run(name, func(t *testing.T) {
			h := newReconcileHarness(t, ReconcileConfig{})
			coin := randomOutpoint(30)
			tx := h.spendTx(coin)
			T := h.addFailed(tx)
			change := h.addOutput(T, 0, "default", true)
			X := h.mineAs(twinOf(t, tx), 6)
			h.spends.spentBy(coin.key(), X, true)
			if recorded {
				if err := writeDeadRecord(context.Background(), h.store, T, DeadTxRecord{Root: X, Depth: 6}); err != nil {
					t.Fatal(err)
				}
			}
			out := h.cycle()
			if out.counts.Malleated != 1 || out.counts.BackfillProven != 0 || h.relinquishCalls() != 0 || !h.listed(change) {
				t.Fatalf("counts=%+v calls=%d listed=%v", out.counts, h.relinquishCalls(), h.listed(change))
			}
			if records := h.kvWithPrefix(reconcileDeadPrefix); len(records) != map[bool]int{false: 0, true: 1}[recorded] {
				t.Fatalf("records %v", records)
			}
		})
	}
}
