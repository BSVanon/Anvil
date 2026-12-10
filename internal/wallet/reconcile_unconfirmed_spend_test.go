package wallet

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

func TestReconcileUnconfirmedProvenSpendFailsConflict(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{ConflictDepth: 6})
	coin := randomOutpoint(801)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, false)

	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusFailed || out.counts.FailedConflict != 1 {
		t.Fatalf("status=%s counts=%+v", h.store.status(T), out.counts)
	}
	if h.store.eventsFor(T, reconcileStatusDoubleSpend) != 1 {
		t.Fatalf("events=%d, want one conflict verdict", h.store.eventsFor(T, reconcileStatusDoubleSpend))
	}
}

func TestReconcileUnconfirmedProvenSpendShallowWaits(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{ConflictDepth: 6})
	coin := randomOutpoint(802)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.spends.spentBy(coin.key(), h.mineConflict(5), false)

	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusUnproven || out.counts.WaitingShallow != 1 {
		t.Fatalf("status=%s counts=%+v", h.store.status(T), out.counts)
	}
}

func TestReconcileUnconfirmedSpendWithoutProofLeavesNoTrace(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{ConflictDepth: 6})
	first, second := randomOutpoint(803), randomOutpoint(804)
	X := h.mineConflict(6)
	h.ev.mu.Lock()
	beef := h.ev.beef[X]
	delete(h.ev.beef, X)
	h.ev.mu.Unlock()
	h.spends.spentBy(first.key(), X, false)

	e := newReconcileEvidence(h.svc, h.spends, h.r.backoff, 6, 10, 0)
	e.beginRow()
	got := e.classifyExternal(context.Background(), first.key(), "self")
	if got.spend != spendShallow || got.competing != X || got.depth != 0 {
		t.Fatalf("unconfirmed without proof = %+v", got)
	}
	if e.faults != 0 || len(e.row.marks) != 1 || e.row.marks[0].source != sourceSpend || e.row.marks[0].faulted {
		t.Fatalf("unconfirmed evidence = faults %d marks %+v", e.faults, e.row.marks)
	}
	_, key, err := walletTxID(X)
	if err != nil {
		t.Fatal(err)
	}
	if e.backoff.held("proof:" + key) {
		t.Fatal("unconfirmed missing proof held the proof key")
	}
	if _, ok := e.conflicts[X]; ok {
		t.Fatal("unconfirmed missing proof was cached")
	}

	h.ev.mu.Lock()
	h.ev.beef[X] = beef
	h.ev.mu.Unlock()
	h.spends.spentBy(second.key(), X, true)
	e.beginRow()
	got = e.classifyExternal(context.Background(), second.key(), "self")
	if got.spend != spendConflict || got.competing != X || got.depth != 6 {
		t.Fatalf("following confirmed spend = %+v", got)
	}
}

// A proven unconfirmed spend marks the row with an answered proof lookup,
// as the confirmed path does, so a proof fault earlier in the pass counts as
// recovered.
func TestReconcileUnconfirmedProvenSpendMarksProofAnswered(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{ConflictDepth: 6})
	coin := randomOutpoint(805)
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, false)

	e := newReconcileEvidence(h.svc, h.spends, h.r.backoff, 6, 10, 0)
	e.beginRow()
	if got := e.classifyExternal(context.Background(), coin.key(), "self"); got.spend != spendConflict {
		t.Fatalf("proven unconfirmed spend = %+v", got)
	}
	var proofMark *evidenceMark
	for i := range e.row.marks {
		if e.row.marks[i].source == sourceProof && e.row.marks[i].subject == X {
			proofMark = &e.row.marks[i]
		}
	}
	if proofMark == nil || !proofMark.answered || proofMark.faulted || e.faults != 0 {
		t.Fatalf("proof mark = %+v faults = %d", proofMark, e.faults)
	}
}
