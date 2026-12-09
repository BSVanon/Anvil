package wallet

import (
	"os"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// gateAWindow is how many cycles the 100k variant runs by default: enough
// for both failure kinds (row 5 and row 6) at full budget. Set
// GATEA_100K_FULL=1 to run it until the reconciler settles instead (about
// 3,400 cycles, minutes without the race detector).
const gateAWindow = 300

// TestGateAHundredThousandIsBounded is Gate A at 100k pending txs, bounds
// only (plan §7), on the synthetic store: 50,000 phantom sweeps of one coin,
// 49,999 adverts in change chains of ten rooted in phantom change, and the
// real sweep last, mined deep. Every cycle stays within the batch, lookup
// and verdict budgets, and no store read exceeds the batch.
func TestGateAHundredThousandIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("100k Gate A pass")
	}
	start := time.Now()
	const (
		phantoms, chainLen, batch, lookups, verdicts = 50_000, 10, 100, 50, 200
		adverts                                      = 49_999
	)
	h := newReconcileHarness(t, ReconcileConfig{Batch: batch, Lookups: lookups, Verdicts: verdicts})
	coin := randomOutpoint(7)
	added := 0
	for i := 0; i < phantoms; i++ {
		parent := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		for j := 0; j < chainLen && added < adverts; j++ {
			parent = h.addPending(h.spendTx(outpoint{txid: parent}), wdk.TxStatusUnproven)
			added++
		}
	}
	realTx := h.spendTx(coin)
	real := h.addPending(realTx, wdk.TxStatusUnproven)
	beef, height := mineAt(t, h.svc, realTx)
	for i := 0; i < gateAMinedDepth; i++ {
		addStatusHeader(t, h.svc, &chainhash.Hash{byte(i), 0xc9})
	}
	h.ev.mu.Lock()
	h.ev.beef[real] = beef
	h.ev.mu.Unlock()
	h.ev.set(real, arcMinedAt(height), wocNotFound())
	h.spends.spentBy(coin.key(), real, true)
	built := time.Since(start)

	const total = phantoms + adverts + 1
	full := os.Getenv("GATEA_100K_FULL") != ""
	cycles := 0
	for {
		if full && h.r.Snapshot().Settled && h.r.Snapshot().Backlog == 0 {
			break
		}
		if !full && cycles == gateAWindow {
			break
		}
		out := h.cycle()
		cycles++
		c := out.counts
		if c.Lookups > lookups || c.Examined > batch || c.FailedConflict+c.FailedAncestry > verdicts || c.Errors != 0 {
			t.Fatalf("cycle %d out of bounds: %+v", cycles, c)
		}
		if cycles > 10*total/batch {
			t.Fatalf("not settled after %d cycles: %+v", cycles, h.r.Snapshot())
		}
	}
	if h.store.maxPage > batch+1 || h.store.maxReturned > batch+1 || h.store.maxKnownIDs > batch || h.store.maxWalletIDs > batch {
		t.Fatalf("a read exceeded the batch: page=%d returned=%d known=%d wallet=%d",
			h.store.maxPage, h.store.maxReturned, h.store.maxKnownIDs, h.store.maxWalletIDs)
	}
	totals := h.r.Snapshot().Totals
	if full && (totals.FailedConflict != phantoms || totals.FailedAncestry != adverts || totals.Mined != 1 || h.store.status(real) != wdk.TxStatusCompleted) {
		t.Fatalf("totals %+v, real %s", totals, h.store.status(real))
	}
	if !full && (totals.FailedConflict == 0 || totals.FailedAncestry == 0) {
		t.Fatalf("the window did not reach both failure kinds: %+v", totals)
	}
	t.Logf("Gate A 100k (full=%v): built in %s; %d cycles (%d page reads), %s; totals failed_conflict=%d failed_ancestry=%d lookups=%d examined=%d",
		full, built.Round(time.Millisecond), cycles, h.store.pageCalls, time.Since(start).Round(time.Millisecond),
		totals.FailedConflict, totals.FailedAncestry, totals.Lookups, totals.Examined)
}
