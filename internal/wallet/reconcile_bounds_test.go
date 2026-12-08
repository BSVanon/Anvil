package wallet

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// TestReconcileHundredThousandPendingIsBounded is T-1.10: over 100,000
// pending transactions, every cycle reads at most one batch (plus the one row
// before the cursor that confirms its place), asks the upstream at most the
// lookup budget, and holds at most one batch of rows; a full pass ends and
// settles the wallet.
func TestReconcileHundredThousandPendingIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("100k synthetic pass")
	}
	const total, batch, lookups = 100_000, 100, 50
	h := newReconcileHarness(t, ReconcileConfig{Batch: batch, Lookups: lookups})
	// One root in 1,000 spends a coin verified unspent (row 9, two lookups);
	// every other row spends the root's output (row 8, no lookup).
	var root string
	for i := 0; i < total; i++ {
		if i%1000 == 0 {
			coin := randomOutpoint(i)
			h.spends.unspent(coin.key())
			root = h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			continue
		}
		h.addPending(h.spendTx(outpoint{txid: root}), wdk.TxStatusUnproven)
	}
	cycles := 0
	for {
		out := h.cycle()
		cycles++
		if out.counts.Lookups > lookups || out.counts.Examined > batch || len(h.store.events) != 0 {
			t.Fatalf("cycle %d out of bounds: %+v", cycles, out.counts)
		}
		if out.ended {
			break
		}
		if cycles > total/batch+5 {
			t.Fatalf("the pass did not end after %d cycles", cycles)
		}
	}
	if h.store.maxPage > batch+1 || h.store.maxReturned > batch+1 || h.store.maxKnownIDs > batch || h.store.maxWalletIDs > batch {
		t.Fatalf("a read exceeded the batch: page=%d returned=%d known=%d wallet=%d",
			h.store.maxPage, h.store.maxReturned, h.store.maxKnownIDs, h.store.maxWalletIDs)
	}
	if cycles != total/batch || h.store.pageCalls != cycles {
		t.Fatalf("cycles=%d page reads=%d, want %d", cycles, h.store.pageCalls, total/batch)
	}
	snap := h.r.Snapshot()
	if !snap.Settled || snap.Backlog != 0 || snap.Totals.WaitingParent != total-total/1000 || snap.Totals.Unknown != total/1000 {
		t.Fatalf("snapshot %+v", snap)
	}
}

// TestReconcileCrashBetweenRecordAndFailureResumes is T-1.11: the dead
// record is written, then the process dies before the toolbox fails T. A
// fresh reconciler over the same storage fails T exactly once, and the pass
// that failed it is not reported clean.
func TestReconcileCrashBetweenRecordAndFailureResumes(t *testing.T) {
	cfg := ReconcileConfig{Batch: 1}
	h := newReconcileHarness(t, cfg)
	coin, other := randomOutpoint(30), randomOutpoint(31)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.spends.unspent(other.key())
	h.addPending(h.spendTx(other), wdk.TxStatusUnproven) // row 9: keeps the pass open
	X := h.mineConflict(6)
	h.spends.spentBy(coin.key(), X, true)
	h.store.update = func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
		panic("process died")
	}
	out := h.cycle()
	if h.store.status(T) != wdk.TxStatusUnproven || out.counts.Errors != 1 || out.ended {
		t.Fatalf("status=%s outcome=%+v", h.store.status(T), out)
	}
	if record, err := readDeadRecord(context.Background(), h.store, T); err != nil || record == nil || record.Root != X {
		t.Fatalf("the record is written before the failure: %+v, %v", record, err)
	}
	if cursor, err := readCursor(context.Background(), h.store); err != nil || !cursor.Dirty || cursor.Offset != 1 {
		t.Fatalf("the open pass that tried a failure must persist dirty: %+v, %v", cursor, err)
	}

	h.store.update = nil
	h.reopen(cfg)
	for i := 0; i < 10 && !h.r.Snapshot().Settled; i++ {
		h.cycle()
		if i == 0 && h.r.Snapshot().Settled {
			t.Fatal("the pass resumed dirty must not settle the wallet")
		}
	}
	if !h.r.Snapshot().Settled || h.store.status(T) != wdk.TxStatusFailed {
		t.Fatalf("snapshot %+v; status=%s", h.r.Snapshot(), h.store.status(T))
	}
	if attempts := h.store.eventsFor(T, reconcileStatusDoubleSpend); attempts != 2 {
		t.Fatalf("failure attempts = %d, want 2 (one crashed, one applied)", attempts)
	}
}

// TestReconcileCursorWriteFailureRepeatsHarmlessly is the other half of
// T-1.11: the verdict lands, then the cursor write fails. The cycle counts as
// failed, the next cycles send no second verdict, and the wallet is verified
// only after a clean pass.
func TestReconcileCursorWriteFailureRepeatsHarmlessly(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(32)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	writes := 0
	h.store.setFail = func(key string) error {
		if key == reconcileCursorKey {
			if writes++; writes == 2 { // the dirty mark lands; the move after the verdict fails
				return errors.New("disk full")
			}
		}
		return nil
	}
	if _, err := h.r.runCycle(context.Background()); err == nil {
		t.Fatal("a failed cursor write must fail the cycle")
	}
	if h.store.status(T) != wdk.TxStatusFailed {
		t.Fatalf("status=%s", h.store.status(T))
	}
	for i := 0; i < 3; i++ {
		h.cycle()
	}
	if !h.r.Snapshot().Settled || h.store.eventsFor(T, reconcileStatusDoubleSpend) != 1 {
		t.Fatalf("snapshot %+v; attempts=%d", h.r.Snapshot(), h.store.eventsFor(T, reconcileStatusDoubleSpend))
	}
}

// TestReconcileRecordWriteFailureSendsNothing: no dead record, no failure.
func TestReconcileRecordWriteFailureSendsNothing(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	coin := randomOutpoint(31)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	h.store.setFail = func(key string) error {
		if strings.HasPrefix(key, reconcileDeadPrefix) {
			return errors.New("disk full")
		}
		return nil
	}
	out := h.cycle()
	if len(h.store.events) != 0 || out.counts.Errors != 1 || h.store.status(T) != wdk.TxStatusUnproven {
		t.Fatalf("events=%d counts=%+v", len(h.store.events), out.counts)
	}
}

// TestReconcileLogsCountsOnly is T-1.12: at info level and above the
// reconciler logs counts only, and a marked line from the toolbox or the
// services is counted and demoted, while unmarked lines pass unchanged.
func TestReconcileLogsCountsOnly(t *testing.T) {
	var buf bytes.Buffer
	base := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	lines := &reconcileLineCounter{}
	toolbox := newReconcileLogger(base, lines).With("component", "storage")

	h := newReconcileHarness(t, ReconcileConfig{})
	h.r.logger, h.r.lines = base, lines
	coin := randomOutpoint(40)
	T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
	h.spends.spentBy(coin.key(), h.mineConflict(6), true)
	h.store.update = func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
		toolbox.Warn("Double spend confirmed - failing the tx", "txID", ev.TxID) // no ctx: unmarked
		return false, nil, nil
	}
	// The toolbox logs through the ctx it is given; stand in for it.
	marked := withReconcileMark(context.Background())
	toolbox.WarnContext(marked, "Double spend confirmed - failing the tx", "txID", T)
	if lines.load() != 1 || buf.Len() != 0 {
		t.Fatalf("marked line: counted=%d output=%q", lines.load(), buf.String())
	}
	h.store.update = func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
		return false, nil, nil
	}
	h.r.cycle(context.Background())
	output := buf.String()
	requireNo64Hex(t, output)
	if !strings.Contains(output, "wallet reconcile cycle") || !strings.Contains(output, `"failed_conflict":1`) {
		t.Fatalf("cycle line missing its counts: %s", output)
	}

	buf.Reset()
	toolbox.Info("an ordinary line", "txID", T)
	if !strings.Contains(buf.String(), T) {
		t.Fatal("an unmarked line must pass unchanged")
	}
}

func TestReconcileVerdictCache(t *testing.T) {
	c := newReconcileVerdictCache(2)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	if !c.hold("AA") || !c.set("bb", wdk.ResultStatusForTxIDMined, 7) {
		t.Fatal("hold and set within the limit")
	}
	if c.set("cc", wdk.ResultStatusForTxIDKnown, 0) {
		t.Fatal("a full cache refuses a new entry")
	}
	if d, ok := c.StatusFor("aa"); !ok || d.Status != "unknown" || d.Depth != nil || d.TxID != "aa" {
		t.Fatalf("held detail %+v %v", d, ok)
	}
	if d, ok := c.StatusFor("BB"); !ok || d.Depth == nil || *d.Depth != 7 {
		t.Fatalf("mined detail %+v %v", d, ok)
	}
	c.release("aa", true)
	now = now.Add(reconcileVerdictCacheTTL)
	if _, ok := c.StatusFor("aa"); ok {
		t.Fatal("an expired entry answers")
	}
	if !c.set("cc", wdk.ResultStatusForTxIDKnown, 0) {
		t.Fatal("expired entries make room")
	}
	if d, ok := c.StatusFor("cc"); !ok || d.Status != "known" || d.Depth == nil || *d.Depth != 0 {
		t.Fatalf("known detail %+v %v", d, ok)
	}
	c.reset()
	if _, ok := c.StatusFor("cc"); ok {
		t.Fatal("reset keeps an entry")
	}
}

func TestReconcileBackoff(t *testing.T) {
	b := newReconcileBackoff()
	now := time.Unix(1000, 0)
	b.now = func() time.Time { return now }
	b.fail("k")
	if !b.held("k") {
		t.Fatal("a fault holds the key")
	}
	now = now.Add(reconcileBackoffBase)
	if b.held("k") {
		t.Fatal("the first hold is the base")
	}
	b.fail("k")
	now = now.Add(reconcileBackoffBase)
	if !b.held("k") {
		t.Fatal("the second hold doubles")
	}
	b.clear("k")
	if b.held("k") {
		t.Fatal("clear releases the key")
	}
}

func TestReconcileUnreadableCursorRestartsDirty(t *testing.T) {
	store := newFakeReconcileStore()
	store.kv[reconcileCursorKey] = []byte("{not json")
	cursor, err := readCursor(context.Background(), store)
	if err != nil || cursor.Offset != 0 || !cursor.Dirty {
		t.Fatalf("cursor %+v, %v", cursor, err)
	}
}

// TestReconcileFailedCycleKeepsBacklog: a failed cycle keeps the published
// backlog and marks the repair active.
func TestReconcileFailedCycleKeepsBacklog(t *testing.T) {
	h := newReconcileHarness(t, ReconcileConfig{})
	h.r.publish(cycleOutcome{started: true, remaining: 7, total: 7}, nil)
	snap := h.r.publish(cycleOutcome{}, errors.New("storage fault"))
	if snap.Backlog != 7 || !snap.LastCycleFailed || !snap.RepairActive() {
		t.Fatalf("snapshot %+v", snap)
	}
	if (ReconcileSnapshot{}).RepairActive() {
		t.Fatal("a disabled reconciler is never active")
	}
}
