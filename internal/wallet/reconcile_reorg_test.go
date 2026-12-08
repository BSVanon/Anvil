package wallet

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReorgFeedHandsTheOrphanedBlockToTheToolbox: a reorg notice reaches
// the toolbox's reorg handler first in the next cycle, its blocks in the
// display hex the proof writers store, so G's known row leaves completed:
// no proof, status reorg. G's wallet row stays completed and its outputs
// stay fundable, which is the toolbox's own handling (reported, unchanged).
func TestReorgFeedHandsTheOrphanedBlockToTheToolbox(t *testing.T) {
	w := newReorgWallet(t, true)
	svc := w.nw.services
	genesis, err := svc.headerStore.HashAtHeight(0)
	if err != nil || genesis.String() != "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f" {
		t.Fatalf("the header store's hashes are not display hex: %v %v", genesis, err)
	}
	stored := *w.known(t).BlockHash
	if stored != localHashAt(t, svc, w.gHeight) {
		t.Fatalf("G's stored block %s is not the local hash at its height", stored)
	}
	if len(fundableOf(t, w.nw, w.G)) == 0 {
		t.Fatal("G's change is not fundable while G is completed")
	}
	if snap := w.cycle(t); !snap.Settled {
		t.Fatalf("the wallet is not settled before the reorg: %+v", snap)
	}

	w.ev.set(w.G, arcNotFound(), wocNotFound())
	notice := w.reorg(t, threeRoots()...)
	named := false
	for _, hash := range notice.OrphanedHashes {
		named = named || hash.String() == stored
	}
	if !named {
		t.Fatal("the notice does not name G's block as stored")
	}
	w.r.queueReorg(notice)
	w.rs.reset()
	snap := w.cycle(t)
	calls := w.rs.calls()
	if len(calls) == 0 || !strings.HasPrefix(calls[0], "handle:") || !strings.Contains(calls[0], stored) {
		t.Fatalf("the feed did not hand G's block to the toolbox first: %v", calls)
	}
	known := w.known(t)
	if known.Status != wdk.ProvenTxStatusReorg || known.BlockHash != nil || len(known.MerklePath) != 0 {
		t.Fatalf("G's known row kept its proof: %s", known.Status)
	}
	if status := walletStatus(t, w.nw, w.G); status != wdk.TxStatusCompleted {
		t.Fatalf("G's wallet row is %s", status)
	}
	if len(fundableOf(t, w.nw, w.G)) == 0 {
		t.Fatal("the toolbox's reorg handler is expected to leave G's change fundable")
	}
	if snap.Cycle.ReorgBlocks != len(notice.OrphanedHashes) || snap.Cycle.ReorgExamined != 1 || snap.Settled {
		t.Fatalf("counts after the reorg: %+v", snap)
	}
	if snap = w.cycle(t); !snap.Settled {
		t.Fatalf("the wallet does not settle once the proofs are checked to the tip: %+v", snap)
	}
}

// TestReorgReprovesAnOrphanedCompletion: once G is mined on the new chain,
// the reorg pass completes it again with the new block. The node's stored
// proof of the orphaned block no longer checks, and counts as none.
func TestReorgReprovesAnOrphanedCompletion(t *testing.T) {
	w := newReorgWallet(t, true)
	svc := w.nw.services
	storeStatusBEEF(t, svc, w.gBEEF)
	w.ev.set(w.G, arcNotFound(), wocNotFound())
	w.r.queueReorg(w.reorg(t, threeRoots()...))
	w.cycle(t)
	if known := w.known(t); known.Status != wdk.ProvenTxStatusReorg {
		t.Fatalf("G is %s after the reorg", known.Status)
	}

	beef, height := mineAt(t, svc, w.gTx)
	w.ev.mu.Lock()
	w.ev.beef[w.G] = beef
	w.ev.mu.Unlock()
	w.ev.set(w.G, arcMinedAt(height), wocNotFound())
	later := time.Now().Add(w.r.cfg.Interval + time.Minute)
	w.r.now = func() time.Time { return later }
	snap := w.cycle(t)
	known := w.known(t)
	if known.Status != wdk.ProvenTxStatusCompleted || known.BlockHeight == nil || *known.BlockHeight != height ||
		known.BlockHash == nil || *known.BlockHash != localHashAt(t, svc, height) {
		t.Fatalf("G not completed again on the new chain: %s", known.Status)
	}
	if status := walletStatus(t, w.nw, w.G); status != wdk.TxStatusCompleted {
		t.Fatalf("G's wallet row is %s", status)
	}
	if snap.Cycle.Mined != 1 || snap.Cycle.ReorgExamined != 1 {
		t.Fatalf("counts: %+v", snap.Cycle)
	}
}

// TestReorgPassPagesPastRowsThatLeaveReorg: with a batch of one, the row a
// cycle completes again leaves status reorg, so the next cycle reads the
// next row at the same offset, not past it.
func TestReorgPassPagesPastRowsThatLeaveReorg(t *testing.T) {
	w := newReorgWallet(t, true)
	svc := w.nw.services
	H := fundStorageWallet(t, w.nw)
	hTx := readKnownTx(t, w.nw, H)
	hBEEF, hHeight := mineAt(t, svc, hTx)
	w.ev.mu.Lock()
	w.ev.beef[H] = hBEEF
	w.ev.mu.Unlock()
	w.ev.set(H, arcMinedAt(hHeight), wocNotFound())
	w.cycle(t)
	if known := knownRow(t, w.nw, H); known.Status != wdk.ProvenTxStatusCompleted {
		t.Fatalf("H is %s", known.Status)
	}

	w.ev.set(w.G, arcNotFound(), wocNotFound())
	w.ev.set(H, arcNotFound(), wocNotFound())
	w.r.queueReorg(w.reorg(t, append(threeRoots(), &chainhash.Hash{0x04, 0xab})...))
	for _, tx := range []*transaction.Transaction{w.gTx, hTx} {
		beef, height := mineAt(t, svc, tx)
		txid := tx.TxID().String()
		w.ev.mu.Lock()
		w.ev.beef[txid] = beef
		w.ev.mu.Unlock()
		w.ev.set(txid, arcMinedAt(height), wocNotFound())
	}
	w.r.cfg.Batch = 1
	w.cycle(t)
	w.cycle(t)
	for _, txid := range []string{w.G, H} {
		if known := knownRow(t, w.nw, txid); known.Status != wdk.ProvenTxStatusCompleted {
			t.Fatalf("a row was passed over: %s after two cycles", known.Status)
		}
	}
}

// TestReorgFailsAnOrphanedCompletionOnAConflict: the new chain mines X, which
// spends G's input, seven deep. G fails on CONFLICT-D with its dead record,
// its outputs leave funding, and its inputs are not restored.
func TestReorgFailsAnOrphanedCompletionOnAConflict(t *testing.T) {
	w := newReorgWallet(t, true)
	input := w.gTx.Inputs[0]
	x := transaction.NewTransaction()
	x.Version = 1
	x.AddInput(&transaction.TransactionInput{SourceTXID: input.SourceTXID, SourceTxOutIndex: input.SourceTxOutIndex,
		UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber})
	x.AddOutput(&transaction.TransactionOutput{Satoshis: 5, LockingScript: &script.Script{0x51}})
	xid := x.TxID().String()
	xBEEF, xRoot := pathAt(t, x, w.gHeight)
	roots := []*chainhash.Hash{xRoot}
	for i := 0; i < 6; i++ {
		roots = append(roots, &chainhash.Hash{byte(0x10 + i), 0xcd})
	}
	w.ev.mu.Lock()
	w.ev.beef[xid] = xBEEF
	w.ev.mu.Unlock()
	w.ev.set(w.G, arcNotFound(), wocNotFound())
	w.spends.spentBy(reconcileOutpoint(input), xid, true)
	if len(fundableOf(t, w.nw, w.G)) == 0 {
		t.Fatal("G's change is not fundable before the reorg")
	}

	w.r.queueReorg(w.reorg(t, roots...))
	w.r.cfg.MinAge = 24 * time.Hour // a reorged completion is never young
	snap := w.cycle(t)
	if status := walletStatus(t, w.nw, w.G); status != wdk.TxStatusFailed {
		t.Fatalf("G is %s, want failed", status)
	}
	if known := w.known(t); known.Status != wdk.ProvenTxStatusDoubleSpend {
		t.Fatalf("G's known row is %s", known.Status)
	}
	record, err := readDeadRecord(context.Background(), w.nw.reconcileStore(), w.G)
	if err != nil || record == nil || record.Root != xid || record.Depth < 6 {
		t.Fatalf("dead record: %+v %v", record, err)
	}
	if fundable := fundableOf(t, w.nw, w.G); len(fundable) != 0 {
		t.Fatalf("G's outputs are still fundable: %d", len(fundable))
	}
	if snap.Cycle.FailedConflict != 1 || snap.Settled {
		t.Fatalf("counts: %+v", snap)
	}
}

// TestReorgCatchUpFindsAMissedReorg: a reorg whose notice never reached the
// reconciler is found from the checkpoint, whose block left the chain.
func TestReorgCatchUpFindsAMissedReorg(t *testing.T) {
	w := newReorgWallet(t, true)
	w.cycle(t)
	check, err := readReorgCheck(context.Background(), w.nw.reconcileStore())
	if tip := w.nw.services.headerStore.Tip(); err != nil || check.Hash == "" || check.Height != tip {
		t.Fatalf("the checkpoint is not at the tip: %+v %v", check, err)
	}
	stored := *w.known(t).BlockHash
	w.ev.set(w.G, arcNotFound(), wocNotFound())
	w.reorg(t, threeRoots()...) // the notice is dropped
	w.rs.reset()
	snap := w.cycle(t)
	calls := w.rs.calls()
	if len(calls) < 2 || calls[0] != "proven" || calls[len(calls)-1] != "handle:"+stored {
		t.Fatalf("the catch-up did not find G's block: %v", calls)
	}
	if known := w.known(t); known.Status != wdk.ProvenTxStatusReorg {
		t.Fatalf("G is %s", known.Status)
	}
	if snap.Cycle.ReorgBlocks != 1 {
		t.Fatalf("reorg blocks %d, want 1", snap.Cycle.ReorgBlocks)
	}
}

// TestReorgCatchUpRepairsAReorgFromBeforeTheRelease: a completion orphaned
// while no reconciler handled reorgs keeps its proof (the old fault); the
// first cycle with the handling checks every stored proof and finds it.
func TestReorgCatchUpRepairsAReorgFromBeforeTheRelease(t *testing.T) {
	w := newReorgWallet(t, false)
	stored := *w.known(t).BlockHash
	w.ev.set(w.G, arcNotFound(), wocNotFound())
	w.reorg(t, threeRoots()...)
	w.cycle(t)
	if known := w.known(t); known.Status != wdk.ProvenTxStatusCompleted || known.BlockHash == nil || *known.BlockHash != stored {
		t.Fatalf("without the handling G's orphaned proof should stay: %s", known.Status)
	}

	w.r.reorgStore = w.rs
	snap := w.cycle(t)
	if known := w.known(t); known.Status != wdk.ProvenTxStatusReorg {
		t.Fatalf("G is %s after the first cycle with the handling", known.Status)
	}
	if snap.Cycle.ReorgBlocks != 1 {
		t.Fatalf("reorg blocks %d, want 1", snap.Cycle.ReorgBlocks)
	}
}

// TestStartReconcileHandlesAReorg: the started reconciler subscribes to the
// header store and hands a reorg to the toolbox on its own.
func TestStartReconcileHandlesAReorg(t *testing.T) {
	nw, _ := newStorageBroadcastWallet(t)
	w := &reorgWallet{nw: nw, ev: newFakeEvidence(), spends: newFakeSpends()}
	nw.services.setChainEvidence(w.ev)
	w.G = fundStorageWallet(t, nw)
	w.gTx = readKnownTx(t, nw, w.G)
	for _, input := range w.gTx.Inputs {
		w.spends.unspent(reconcileOutpoint(input))
	}
	w.gBEEF, w.gHeight = mineAt(t, nw.services, w.gTx)
	addStatusHeader(t, nw.services, &chainhash.Hash{0x77})
	w.ev.mu.Lock()
	w.ev.beef[w.G] = w.gBEEF
	w.ev.mu.Unlock()
	w.ev.set(w.G, arcMinedAt(w.gHeight), wocNotFound())
	nw.reconcile.markScanned() // the first cycle runs at once
	if err := nw.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond}, w.spends); err != nil {
		t.Fatal(err)
	}
	defer nw.Close()
	waitKnownStatus(t, nw, w.G, wdk.ProvenTxStatusCompleted)
	w.ev.set(w.G, arcNotFound(), wocNotFound())
	notice := w.reorg(t, threeRoots()...)
	waitKnownStatus(t, nw, w.G, wdk.ProvenTxStatusReorg)
	// The feed hands over both orphaned blocks; the catch-up alone would
	// find only G's.
	deadline := time.Now().Add(10 * time.Second)
	for nw.ReconcileSnapshot().Totals.ReorgBlocks < len(notice.OrphanedHashes) {
		if time.Now().After(deadline) {
			t.Fatalf("the feed did not reach the toolbox: %+v", nw.ReconcileSnapshot().Totals)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// windowStore records the lowest height of every stored-proof read, and has
// no stored proofs.
type windowStore struct {
	reorgStore
	from []uint32
}

func (s *windowStore) ProvenPage(_ context.Context, from, _ uint32, _, _ int) ([]*entity.KnownTx, error) {
	s.from = append(s.from, from)
	return nil, nil
}

// TestReorgCatchUpWindowCoversTheConflictDepth: a window check reaches the
// conflict depth below its height when that is deeper than 144 blocks.
func TestReorgCatchUpWindowCoversTheConflictDepth(t *testing.T) {
	w := newReorgWallet(t, true)
	svc := w.nw.services
	for svc.headerStore.Tip() < 300 {
		addStatusHeader(t, svc, &chainhash.Hash{0x55})
	}
	tip := svc.headerStore.Tip()
	ctx := context.Background()
	if err := writeReorgCheck(ctx, w.nw.reconcileStore(), reorgCheck{Height: tip}); err != nil {
		t.Fatal(err)
	}
	rs := &windowStore{reorgStore: w.nw.reconcileStore()}
	w.r.reorgStore = rs
	w.r.cfg.ConflictDepth = 200
	w.cycle(t)
	if len(rs.from) == 0 || rs.from[0] != tip-200+1 {
		t.Fatalf("the window began at %v, want %d", rs.from, tip-200+1)
	}
}

func waitKnownStatus(t *testing.T, nw *NodeWallet, txid string, want wdk.ProvenTxReqStatus) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		known := knownRow(t, nw, txid)
		if known.Status == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("known status %s, want %s", known.Status, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// orphanStore is the real reorg store with its stored proofs replaced by
// rows at height 1 that each name a distinct block this node does not have.
type orphanStore struct {
	*recordingReorgStore
	rows []*entity.KnownTx
}

func (s *orphanStore) ProvenPage(_ context.Context, _, _ uint32, offset, limit int) ([]*entity.KnownTx, error) {
	if offset >= len(s.rows) {
		return nil, nil
	}
	return s.rows[offset:min(offset+limit, len(s.rows))], nil
}

func newOrphanStore(w *reorgWallet, blocks int) *orphanStore {
	s := &orphanStore{recordingReorgStore: w.rs}
	for i := 0; i < blocks; i++ {
		height, hash := uint32(1), fmt.Sprintf("%064x", i+1)
		s.rows = append(s.rows, &entity.KnownTx{BlockHeight: &height, BlockHash: &hash})
	}
	return s
}

// TestReorgCatchUpRefusesTooManyOrphanedBlocks: a catch-up step that finds
// more orphaned blocks than the deepest reorg the header store adopts hands
// none to the toolbox, keeps its checkpoint, and holds the wallet unsettled;
// at the limit it hands them all over.
func TestReorgCatchUpRefusesTooManyOrphanedBlocks(t *testing.T) {
	for _, tc := range []struct {
		blocks  int
		refused bool
	}{{reorgOrphanMax + 1, true}, {reorgOrphanMax, false}} {
		t.Run(fmt.Sprint(tc.blocks), func(t *testing.T) {
			w := newReorgWallet(t, true)
			ctx, store := context.Background(), w.nw.reconcileStore()
			if err := writeReorgCheck(ctx, store, reorgCheck{Height: w.nw.services.headerStore.Tip()}); err != nil {
				t.Fatal(err)
			}
			before, _ := readReorgCheck(ctx, store)
			w.r.reorgStore = newOrphanStore(w, tc.blocks)
			w.rs.reset()
			snap := w.cycle(t)
			after, _ := readReorgCheck(ctx, store)
			handed := 0
			for _, call := range w.rs.calls() {
				if strings.HasPrefix(call, "handle:") {
					handed += len(strings.Split(strings.TrimPrefix(call, "handle:"), ","))
				}
			}
			if tc.refused {
				if snap.Cycle.ReorgRefused != 1 || handed != 0 || snap.Settled || after != before {
					t.Fatalf("not refused: %d handed, %+v, check %+v -> %+v", handed, snap, before, after)
				}
				return
			}
			if snap.Cycle.ReorgRefused != 0 || handed != tc.blocks || snap.Cycle.ReorgBlocks != tc.blocks {
				t.Fatalf("not handed over: %d handed, %+v", handed, snap.Cycle)
			}
		})
	}
}
