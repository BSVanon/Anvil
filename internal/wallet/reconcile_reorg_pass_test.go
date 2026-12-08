package wallet

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// harnessReorgStore serves the fake store's known rows in status reorg, in
// txid order, and holds no stored proofs for the catch-up to check.
type harnessReorgStore struct{ store *fakeReconcileStore }

func (s harnessReorgStore) HandleReorg(context.Context, []string) error { return nil }

func (s harnessReorgStore) ProvenPage(context.Context, uint32, uint32, int, int) ([]*entity.KnownTx, error) {
	return nil, nil
}

func (s harnessReorgStore) ReorgPage(_ context.Context, offset, limit int) ([]*entity.KnownTx, error) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	var rows []*entity.KnownTx
	for _, known := range s.store.known {
		if known.Status == wdk.ProvenTxStatusReorg {
			copied := *known
			rows = append(rows, &copied)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].TxID < rows[j].TxID })
	if offset >= len(rows) {
		return nil, nil
	}
	return rows[offset:min(offset+limit, len(rows))], nil
}

// addReorged adds a wallet row with status for a transaction whose known
// row the toolbox's reorg handler moved to status reorg.
func (h *reconcileHarness) addReorged(raw []byte, txid string, status wdk.TxStatus) {
	h.store.add(&entity.Transaction{Status: status, TxID: &txid, CreatedAt: time.Now().Add(-time.Hour)},
		&entity.KnownTx{TxID: txid, Status: wdk.ProvenTxStatusReorg, RawTx: raw})
}

// TestReorgPassLeavesARowThatIsNotCompleted: a known row in status reorg
// whose wallet row is failed is not the reorg pass's, even when the chain
// shows it mined: the pass sends the toolbox nothing for it.
func TestReorgPassLeavesARowThatIsNotCompleted(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	h.r.reorgStore = harnessReorgStore{h.store}
	fx := provenFixture(t, h.svc, 4242, h.svc.headerStore.Tip()+1)
	root, err := fx.path.ComputeRoot(fx.tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	height := addStatusHeader(t, h.svc, root)
	h.ev.mu.Lock()
	h.ev.beef[fx.txid] = fx.beef
	h.ev.mu.Unlock()
	h.ev.set(fx.txid, arcMinedAt(height), wocNotFound())
	h.addReorged(fx.tx.Bytes(), fx.txid, wdk.TxStatusFailed)

	out := h.cycle()
	if out.reorg == nil || out.counts.ReorgExamined != 0 || len(h.store.events) != 0 || h.store.status(fx.txid) != wdk.TxStatusFailed {
		t.Fatalf("the reorg pass touched a failed row: %+v, %d events, %s", out.counts, len(h.store.events), h.store.status(fx.txid))
	}
}

// TestReorgPassDeadRecordMarksTheRunningPass: a dead record the reorg pass
// writes can resolve a row the running pending pass already passed, so that
// pass is marked dirty and cannot settle.
func TestReorgPassDeadRecordMarksTheRunningPass(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	h.r.reorgStore = harnessReorgStore{h.store}
	for i := 0; i < 4; i++ {
		coin := randomOutpoint(40 + i)
		h.spends.unspent(coin.key())
		h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	}
	h.cycle()
	ctx := context.Background()
	if cursor, err := readCursorAt(ctx, h.store, reconcileCursorKey); err != nil || cursor.LastID == 0 || cursor.Dirty {
		t.Fatalf("the pending pass is not mid-way and clean: %+v %v", cursor, err)
	}

	coin := randomOutpoint(50)
	T := h.spendTx(coin)
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, true)
	h.addReorged(T.Bytes(), T.TxID().String(), wdk.TxStatusCompleted)
	h.r.reorgNext = time.Time{} // the reorg pass is due
	out := h.cycle()
	if out.counts.FailedConflict != 1 || out.counts.ReorgExamined != 1 {
		t.Fatalf("the reorg pass did not fail T: %+v", out.counts)
	}
	if cursor, err := readCursorAt(ctx, h.store, reconcileCursorKey); err != nil || cursor.LastID == 0 || !cursor.Dirty {
		t.Fatalf("the running pending pass was not marked: %+v %v", cursor, err)
	}
}
