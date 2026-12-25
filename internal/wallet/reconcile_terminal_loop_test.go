package wallet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// pageLoopStore counts the backfill's failed-scope page reads and, past
// limit, fails them, so a backfill that would read the same page forever
// ends with errPageLoop instead of hanging the test.
type pageLoopStore struct {
	*fakeReconcileStore
	reads, limit int
}

var errPageLoop = errors.New("the backfill kept reading pages")

func (s *pageLoopStore) FailedPage(ctx context.Context, offset, limit int) ([]*entity.Transaction, error) {
	s.reads++
	if s.reads > s.limit {
		return nil, errPageLoop
	}
	return s.fakeReconcileStore.FailedPage(ctx, offset, limit)
}

// cycleWithin runs one cycle and publishes it, failing the test when the
// cycle does not end within the timeout.
func (h *reconcileHarness) cycleWithin(timeout time.Duration) cycleOutcome {
	h.t.Helper()
	type result struct {
		out cycleOutcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := h.r.runCycle(context.Background())
		done <- result{out, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			h.t.Fatalf("cycle: %v", res.err)
		}
		h.r.publish(res.out, nil)
		return res.out
	case <-time.After(timeout):
		h.t.Fatal("the cycle did not end")
	}
	return cycleOutcome{}
}

// TestReconcileWhollySkippedPageDoesNotLoop is fix 3 item 1, the review's
// trace: batch 1, failed rows 10 and 20, and an older row 5 that fails after
// the first cycle. The next cycle's page from offset 0 holds rows 5 and 10,
// both at or before the cursor: a full page wholly skipped. It must be
// re-sought, not taken as an empty page and read again forever. The cycle
// ends, takes row 20 and ends the pass; the next pass takes row 5.
func TestReconcileWhollySkippedPageDoesNotLoop(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 1})
	coins := []outpoint{randomOutpoint(5100), randomOutpoint(5101), randomOutpoint(5102)}
	for _, coin := range coins {
		h.spends.unspent(coin.key())
	}
	five := h.addPending(h.spendTx(coins[0]), wdk.TxStatusUnproven)
	h.addFailed(h.spendTx(coins[1]))
	h.addFailed(h.spendTx(coins[2]))
	store := &pageLoopStore{fakeReconcileStore: h.store, limit: 50}
	h.r.store = store
	if out := h.cycleWithin(10 * time.Second); out.fillErr != nil || out.counts.BackfillExamined != 1 {
		t.Fatalf("the first cycle: error %v, examined %d", out.fillErr, out.counts.BackfillExamined)
	}
	if cursor, err := readCursorAt(context.Background(), h.store, reconcileFillCursorKey); err != nil ||
		cursor.Offset != 1 || cursor.LastID != 2 {
		t.Fatalf("cursor %+v (%v), want offset 1 after row 2", cursor, err)
	}
	h.failByToolbox(five)
	store.reads = 0
	out := h.cycleWithin(10 * time.Second)
	if out.fillErr != nil || store.reads > 6 {
		t.Fatalf("the backfill read %d pages (error %v): it read the same page again", store.reads, out.fillErr)
	}
	if out.fill == nil || !out.fill.ended || out.counts.BackfillExamined != 1 {
		t.Fatalf("the cycle made no progress: fill %+v, examined %d", out.fill, out.counts.BackfillExamined)
	}
	if out := h.cycleWithin(10 * time.Second); out.fillErr != nil || out.counts.BackfillExamined != 1 {
		t.Fatalf("the next pass: error %v, examined %d, want the older row", out.fillErr, out.counts.BackfillExamined)
	}
}
