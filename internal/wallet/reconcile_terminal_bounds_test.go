package wallet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
)

// pageFailStore fails the backfill's failNth failed-scope page read, counted
// from the last arm.
type pageFailStore struct {
	*fakeReconcileStore
	calls, failNth int
}

var errPageRead = errors.New("failed page read")

func (s *pageFailStore) FailedPage(ctx context.Context, offset, limit int) ([]*entity.Transaction, error) {
	s.calls++
	if s.calls == s.failNth {
		return nil, errPageRead
	}
	return s.fakeReconcileStore.FailedPage(ctx, offset, limit)
}

// TestReconcileLaterPageReadFailsTheCycle is fix 2 item 1: a failed read of
// a later page within one cycle fails the backfill, as a failed page read
// always did: the cycle counts as failed. The rows the earlier page ran are
// kept: the cursor moves past them, and the next cycle goes on from there.
func TestReconcileLaterPageReadFailsTheCycle(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{Batch: 10})
	store := h.counting()
	h.deadChains(1, 30, 4800) // one root, then 29 members marked by the first pass
	start := time.Now()
	h.fillPass(store, start, 0)
	failing := &pageFailStore{fakeReconcileStore: h.store, failNth: 2}
	h.r.store = failing
	out := h.cycle() // page 1: the root and nine marked members; page 2 fails
	if !errors.Is(out.fillErr, errPageRead) {
		t.Fatalf("the backfill error is %v, want the page read's", out.fillErr)
	}
	if snap := h.r.Snapshot(); !snap.LastCycleFailed {
		t.Fatalf("a cycle whose later page read failed did not count as failed: %+v", snap)
	}
	if out.fill == nil || out.counts.BackfillExamined != 10 {
		t.Fatalf("the first page's rows were not kept: fill %+v, examined %d", out.fill, out.counts.BackfillExamined)
	}
	cursor, err := readCursorAt(context.Background(), h.store, reconcileFillCursorKey)
	if err != nil || cursor.Offset != 10 {
		t.Fatalf("cursor %+v (%v), want offset 10", cursor, err)
	}
	failing.failNth = 0
	out = h.cycle()
	if out.fillErr != nil || h.r.Snapshot().LastCycleFailed || out.counts.BackfillExamined != 20 || !out.fill.ended {
		t.Fatalf("the next cycle: error %v, examined %d, ended %v", out.fillErr, out.counts.BackfillExamined, out.fill.ended)
	}
}

// TestReconcileTerminalReadCapCutsInsideAPage is fix 2 item 2: one page's
// mark checks stop at the cycle's terminal read cap. A page of marked rows
// checked with the cap nearly spent is cut at its first marked row checked at
// or past the cap, so the reads pass the cap by at most that page's mark
// reads and chunked reads (taken before any check) plus one row's checks.
func TestReconcileTerminalReadCapCutsInsideAPage(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	store := h.counting()
	h.deadChains(2, 50, 4900)
	h.fillPass(store, time.Now(), 0)
	page, err := h.store.FailedPage(context.Background(), 0, 100)
	if err != nil || len(page) != 100 {
		t.Fatalf("page %d rows (%v)", len(page), err)
	}
	c := &reconcileCycle{r: h.r, now: h.r.now(), dead: make(map[string]DeadTxRecord)}
	c.termReads = reconcileTerminalSkipReads - 300
	marks, cut, _ := c.terminalMarks(context.Background(), page, 100)
	if cut <= 0 || cut >= len(page) {
		t.Fatalf("the page was cut at %d of %d, want inside it", cut, len(page))
	}
	before := len(page) + 2*readChunks(98) // mark reads and the chunked reads
	if limit := reconcileTerminalSkipReads + before + deadChainReadsPerSkip; c.termReads > limit {
		t.Fatalf("%d terminal reads, want at most %d", c.termReads, limit)
	}
	for i := range marks {
		if i >= cut {
			t.Fatalf("a mark past the cut (%d >= %d) was kept", i, cut)
		}
	}
}
