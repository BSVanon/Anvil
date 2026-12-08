package wallet

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReconcileStaleDeadRecordFailsNoChild is R-A, on a real toolbox wallet:
// F's dead record is written, then the toolbox's re-check sees F and keeps
// it, so the record is stale. On the next pass F is seen while its coin is
// spent by a mined conflict, a contradiction, and F stays. T1, whose only
// input is F's output, must wait on F: a dead record counts only when the
// parent is failed.
func TestReconcileStaleDeadRecordFailsNoChild(t *testing.T) {
	ctx := context.Background()
	p := newPhantomWallet(t)
	if n := len(readKnownTx(t, p.nw, p.T1).Inputs); n != 1 {
		t.Fatalf("T1 has %d inputs, want only F's output", n)
	}
	p.ev.left[p.F] = 1 // the reconciler's first probe sees nothing; every later probe sees F
	r := p.reconciler(t)

	// Pass 1, the override bypassed: the toolbox's own re-check keeps F.
	if _, err := r.runCycle(ctx); err != nil {
		t.Fatal(err)
	}
	if p.status(t, p.F) == wdk.TxStatusFailed || p.status(t, p.T1) == wdk.TxStatusFailed {
		t.Fatal("pass 1 must leave F and T1 in place")
	}
	if record, err := p.nw.ReadDeadRecord(ctx, p.F); err != nil || record == nil {
		t.Fatalf("F's dead record is written before the toolbox is told: %+v, %v", record, err)
	}

	// Pass 2: F is seen, a contradiction; its record is stale.
	p.nw.SetStatusOverride(r.cache)
	outcome, err := r.runCycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := outcome.counts
	if !outcome.started || c.Contradictions == 0 || p.status(t, p.F) == wdk.TxStatusFailed {
		t.Fatalf("pass 2 counts %+v; F must be a kept contradiction", c)
	}
	if p.status(t, p.T1) == wdk.TxStatusFailed || c.FailedAncestry != 0 || c.WaitingParent == 0 {
		t.Fatalf("T1 failed on F's stale record: counts %+v", c)
	}
	if record, err := p.nw.ReadDeadRecord(ctx, p.T1); err != nil || record != nil {
		t.Fatalf("T1 got a dead record from its parent's stale one: %+v, %v", record, err)
	}
}

// TestReconcileDamagedRawTxIsOneRowsError is R-B: a stored raw transaction
// that does not parse, and one whose parse panics, are each that row's
// error; the rows after them are examined and the cursor moves on.
func TestReconcileDamagedRawTxIsOneRowsError(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 5})
	var txids []string
	for i := 0; i < 7; i++ {
		coin := randomOutpoint(800 + i)
		h.spends.unspent(coin.key())
		txids = append(txids, h.addPending(h.spendTx(coin), wdk.TxStatusUnproven))
	}
	h.store.mu.Lock()
	h.store.known[txids[1]].RawTx = []byte{0x01, 0x00, 0x00}
	panicky := append([]byte(nil), h.store.known[txids[2]].RawTx...)
	h.store.mu.Unlock()
	parse := reconcileParseTx
	t.Cleanup(func() { reconcileParseTx = parse })
	reconcileParseTx = func(raw []byte) (*transaction.Transaction, error) {
		if bytes.Equal(raw, panicky) {
			panic("damaged stored transaction")
		}
		return parse(raw)
	}

	outcome, err := h.r.safeCycle(context.Background())
	if err != nil {
		t.Fatalf("one damaged row stopped the cycle: %v", err)
	}
	if c := outcome.counts; c.Examined != 5 || c.Errors != 2 || c.Unknown != 3 || outcome.ended {
		t.Fatalf("counts %+v", c)
	}
	cursor, err := readCursor(context.Background(), h.store)
	if err != nil || cursor.LastID != 5 || cursor.Offset != 5 {
		t.Fatalf("cursor %+v, %v; want past the fifth row", cursor, err)
	}
	h.r.publish(outcome, nil)
	if next := h.cycle(); next.counts.Examined != 2 || !next.ended {
		t.Fatalf("the pass did not finish: %+v", next.counts)
	}
}

// TestReconcileUnreadableRecordHoldsOnlyItsChildren is R-B: a failed wallet
// parent whose dead record does not decode makes its child wait, counted as
// an error; every other row is examined and the cursor moves on.
func TestReconcileUnreadableRecordHoldsOnlyItsChildren(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 5})
	unspent := func(i int) string {
		coin := randomOutpoint(820 + i)
		h.spends.unspent(coin.key())
		return h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	}
	parent := h.addPending(h.spendTx(randomOutpoint(819)), wdk.TxStatusFailed)
	h.store.kv[reconcileDeadPrefix+parent] = []byte("{damaged")
	unspent(0)
	child := h.addPending(h.spendTx(outpoint{txid: parent}), wdk.TxStatusUnproven)
	for i := 1; i <= 4; i++ {
		unspent(i)
	}

	outcome, err := h.r.safeCycle(context.Background())
	if err != nil {
		t.Fatalf("one unreadable record stopped the cycle: %v", err)
	}
	if c := outcome.counts; c.Examined != 5 || c.Errors != 1 || c.Unknown != 4 || c.FailedAncestry != 0 {
		t.Fatalf("counts %+v", c)
	}
	if len(outcome.unsettled) != 1 || h.store.status(child) != wdk.TxStatusUnproven || len(h.store.events) != 0 {
		t.Fatalf("unsettled %+v; the child must wait, unchanged", outcome.unsettled)
	}
	if cursor, err := readCursor(context.Background(), h.store); err != nil || cursor.LastID == 0 || cursor.Offset != 5 {
		t.Fatalf("cursor %+v, %v; want past the fifth row", cursor, err)
	}
}

// examinedStore records every row a cycle reads, by txid.
type examinedStore struct {
	*fakeReconcileStore
	mu   sync.Mutex
	seen map[string]int
}

func (s *examinedStore) KnownTxs(ctx context.Context, txids []string) (map[string]*entity.KnownTx, error) {
	s.mu.Lock()
	for _, txid := range txids {
		s.seen[txid]++
	}
	s.mu.Unlock()
	return s.fakeReconcileStore.KnownTxs(ctx, txids)
}

// TestReconcileSeekSkipsNoRowWhenRowsLeave is R-H: rows below the cursor
// leave the scope between two cycles, which moves every later row's offset.
// The pass still examines each remaining row exactly once.
func TestReconcileSeekSkipsNoRowWhenRowsLeave(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 3, MinAge: 24 * time.Hour})
	store := &examinedStore{fakeReconcileStore: h.store, seen: map[string]int{}}
	h.r = newReconciler(store, h.svc, h.spends, ReconcileConfig{Batch: 3, MinAge: 24 * time.Hour}, &reconcileLineCounter{}, nil)
	h.r.pace = 0
	var txids []string
	for i := 0; i < 10; i++ {
		txids = append(txids, h.addPending(h.spendTx(randomOutpoint(840+i)), wdk.TxStatusUnproven))
	}
	if out := h.cycle(); out.counts.Young != 3 || out.ended {
		t.Fatalf("first cycle %+v", out.counts)
	}
	h.store.mu.Lock()
	h.store.rows[0].Status, h.store.rows[1].Status = wdk.TxStatusCompleted, wdk.TxStatusCompleted
	h.store.scope = nil
	h.store.mu.Unlock()

	young := 3
	for i := 0; i < 10; i++ {
		out := h.cycle()
		young += out.counts.Young
		if out.ended {
			break
		}
	}
	for i, txid := range txids {
		if store.seen[txid] != 1 {
			t.Fatalf("row %d examined %d times in the pass", i+1, store.seen[txid])
		}
	}
	if young != 10 {
		t.Fatalf("the pass examined %d rows, want 10", young)
	}
}
