package wallet

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
)

// recheckEvidence counts the probes made during the simulated toolbox
// re-check, and answers each of them with a sighting: had the re-check
// reached the probe, the toolbox would promote T instead of failing it.
type recheckEvidence struct {
	*fakeEvidence
	inRecheck atomic.Bool
	mu        sync.Mutex
	reached   map[string]int
}

func (e *recheckEvidence) ProbeTxSources(ctx context.Context, txid string) []spv.TxSourceAnswer {
	if e.inRecheck.Load() {
		e.mu.Lock()
		e.reached[txid]++
		e.mu.Unlock()
		return []spv.TxSourceAnswer{arcSaid("SEEN_ON_NETWORK"), wocNotFound()}
	}
	return e.fakeEvidence.ProbeTxSources(ctx, txid)
}

func (e *recheckEvidence) reachedFor(txid string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reached[txid]
}

// toolboxRecheck makes the fake store re-check a DOUBLE_SPEND_ATTEMPTED
// event as the toolbox does (process_confirm_double_spends.go
// checkTxsKnownToNetwork): up to three status queries about the reported
// txid alone; an error reads as not known, and a known or mined answer
// promotes the transaction instead of failing it. during runs before each
// query.
func toolboxRecheck(t *testing.T, h *reconcileHarness, e *recheckEvidence, during func()) *atomic.Int32 {
	queries := &atomic.Int32{}
	h.store.update = func(ev wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
		if ev.Status != reconcileStatusDoubleSpend {
			return false, nil, nil
		}
		e.inRecheck.Store(true)
		defer e.inRecheck.Store(false)
		for attempt := 0; attempt < 3; attempt++ {
			if during != nil {
				during()
			}
			queries.Add(1)
			result, err := h.svc.GetStatusForTxIDs(context.Background(), []string{ev.TxID})
			if err != nil || result == nil || result.Status != wdk.GetStatusSuccess {
				continue
			}
			for _, detail := range result.Results {
				if detail.Status != wdk.ResultStatusForTxIDNotFound.String() {
					t.Errorf("the re-check of a reported tx was answered %q", detail.Status)
					return true, nil, nil // promoted: T is kept
				}
			}
		}
		return false, nil, nil // confirmed: the store fails T
	}
	return queries
}

func newRecheckHarness(t *testing.T, cfg ReconcileConfig) (*reconcileHarness, *recheckEvidence) {
	h := newReconcileHarness(t, cfg)
	e := &recheckEvidence{fakeEvidence: h.ev, reached: map[string]int{}}
	h.svc.setChainEvidence(e)
	return h, e
}

// TestReconcileRecheckOfAReportedTxNeverReachesTheProbe is the coverage duty:
// the toolbox's re-check of a tx the reconciler reports dead is answered by
// the reconciler's held verdict, never by the probe, even when the cache's
// clock passes its TTL during the re-check, when the cache is full of other
// evidence, and after a restart between the report and the re-check.
func TestReconcileRecheckOfAReportedTxNeverReachesTheProbe(t *testing.T) {
	setup := func(t *testing.T, cfg ReconcileConfig) (*reconcileHarness, *recheckEvidence, string) {
		h, e := newRecheckHarness(t, cfg)
		coin := randomOutpoint(70)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		return h, e, T
	}
	check := func(t *testing.T, h *reconcileHarness, e *recheckEvidence, T string, queries *atomic.Int32) {
		t.Helper()
		if reached := e.reachedFor(T); reached != 0 {
			t.Fatalf("the re-check reached the probe %d times", reached)
		}
		if queries.Load() == 0 || h.store.status(T) != wdk.TxStatusFailed {
			t.Fatalf("queries=%d status=%s", queries.Load(), h.store.status(T))
		}
		if _, held := h.r.cache.StatusFor(T); !held {
			t.Fatal("an applied failure keeps answering unknown")
		}
	}

	t.Run("plain", func(t *testing.T) {
		h, e, T := setup(t, ReconcileConfig{})
		queries := toolboxRecheck(t, h, e, nil)
		h.cycle()
		check(t, h, e, T, queries)
	})

	t.Run("cache clock passes the TTL during the re-check", func(t *testing.T) {
		h, e, T := setup(t, ReconcileConfig{})
		queries := toolboxRecheck(t, h, e, func() {
			h.r.cache.mu.Lock()
			h.r.cache.now = func() time.Time { return time.Now().Add(2 * reconcileVerdictCacheTTL) }
			h.r.cache.mu.Unlock()
		})
		h.cycle()
		if reached := e.reachedFor(T); reached != 0 || h.store.status(T) != wdk.TxStatusFailed || queries.Load() == 0 {
			t.Fatalf("reached=%d status=%s queries=%d", reached, h.store.status(T), queries.Load())
		}
	})

	t.Run("cache full of other evidence", func(t *testing.T) {
		h, e := newRecheckHarness(t, ReconcileConfig{})
		for i := 0; i < 2; i++ { // row 4: seen, with an unspent input
			coin := randomOutpoint(80 + i)
			h.spends.unspent(coin.key())
			seen := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
			h.ev.set(seen, arcSaid("SEEN_ON_NETWORK"), wocNotFound())
		}
		coin := randomOutpoint(85)
		T := h.addPending(h.spendTx(coin), wdk.TxStatusUnproven)
		h.spends.spentBy(coin.key(), h.mineConflict(6), true)
		h.r.cache.limit = 1
		queries := toolboxRecheck(t, h, e, func() {
			if h.r.cache.set(randomOutpoint(86).txid, wdk.ResultStatusForTxIDKnown, 0) {
				t.Error("an entry displaced the held verdict")
			}
		})
		out := h.cycle()
		if out.counts.Seen != 2 {
			t.Fatalf("counts %+v", out.counts)
		}
		check(t, h, e, T, queries)
	})

	t.Run("restart between the report and the re-check", func(t *testing.T) {
		cfg := ReconcileConfig{}
		h, e, T := setup(t, cfg)
		h.store.update = func(wdk.BroadcastStatusEvent) (bool, []wdk.TxSynchronizedStatus, error) {
			panic("process died") // after the report, before the re-check
		}
		h.cycle()
		if _, ok := h.r.cache.StatusFor(T); ok || h.store.status(T) != wdk.TxStatusUnproven {
			t.Fatalf("a dead call left its hold, or changed T: status=%s", h.store.status(T))
		}
		h.reopen(cfg)
		queries := toolboxRecheck(t, h, e, nil)
		for i := 0; i < 3 && h.store.status(T) != wdk.TxStatusFailed; i++ {
			h.cycle()
		}
		check(t, h, e, T, queries)
		if attempts := h.store.eventsFor(T, reconcileStatusDoubleSpend); attempts != 2 {
			t.Fatalf("reports = %d, want 2", attempts)
		}
	})
}

// validOverrideShape is the override contract: mined at depth >= 1, known at
// depth nil or 0, unknown with no depth.
func validOverrideShape(d wdk.TxStatusDetail) bool {
	switch d.Status {
	case wdk.ResultStatusForTxIDMined.String():
		return d.Depth != nil && *d.Depth >= 1
	case wdk.ResultStatusForTxIDKnown.String():
		return d.Depth == nil || *d.Depth == 0
	case wdk.ResultStatusForTxIDNotFound.String():
		return d.Depth == nil
	}
	return false
}

func TestReconcileVerdictCacheShapesAndHolds(t *testing.T) {
	c := newReconcileVerdictCache(3)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	for _, refused := range []struct {
		status wdk.ResultStatusForTxID
		depth  int
	}{{wdk.ResultStatusForTxIDMined, 0}, {wdk.ResultStatusForTxIDMined, -2},
		{wdk.ResultStatusForTxIDNotFound, 0}, {"seen", 0}, {"", 0}} {
		if c.set("aa", refused.status, refused.depth) {
			t.Fatalf("set accepted %q at depth %d", refused.status, refused.depth)
		}
	}
	if !c.set("aa", wdk.ResultStatusForTxIDKnown, 9) || !c.set("bb", wdk.ResultStatusForTxIDMined, 1) || !c.hold("cc") {
		t.Fatal("valid entries")
	}
	for _, txid := range []string{"aa", "bb", "cc"} {
		if d, ok := c.StatusFor(txid); !ok || !validOverrideShape(d) {
			t.Fatalf("%s answered %+v", txid, d)
		}
	}
	if c.set("cc", wdk.ResultStatusForTxIDKnown, 0) || c.hold("cc") {
		t.Fatal("a held verdict was replaced or held twice")
	}
	now = now.Add(10 * reconcileVerdictCacheTTL)
	c.reset()
	if d, ok := c.StatusFor("cc"); !ok || d.Status != "unknown" {
		t.Fatalf("a held verdict expired or was reset: %+v %v", d, ok)
	}
	if _, ok := c.StatusFor("aa"); ok {
		t.Fatal("reset keeps unheld evidence")
	}

	// A hold evicts unheld evidence when the cache is full; only holds refuse.
	if !c.set("dd", wdk.ResultStatusForTxIDKnown, 0) || !c.set("ee", wdk.ResultStatusForTxIDKnown, 0) {
		t.Fatal("room for evidence")
	}
	if !c.hold("ff") || !c.hold("gg") || c.hold("hh") {
		t.Fatal("holds evict evidence, and refuse only when every entry is held")
	}
	c.release("ff", false)
	if _, ok := c.StatusFor("ff"); ok {
		t.Fatal("a failure not applied keeps its verdict")
	}
	c.release("gg", true)
	if d, ok := c.StatusFor("gg"); !ok || !validOverrideShape(d) || d.Status != "unknown" {
		t.Fatalf("an applied failure answers %+v %v", d, ok)
	}
	now = now.Add(reconcileVerdictCacheTTL)
	if _, ok := c.StatusFor("gg"); ok {
		t.Fatal("a released verdict outlives its TTL")
	}
}

// TestReconcileCacheAnswersPassTheOverrideHook: every shape the cache answers
// (known, mined at depth >= 1, and a held unknown) passes the services' own
// shape check, end to end through GetStatusForTxIDs.
func TestReconcileCacheAnswersPassTheOverrideHook(t *testing.T) {
	svc := tmpServices(t)
	c := newReconcileVerdictCache(4)
	known, mined, held := randomOutpoint(90).txid, randomOutpoint(91).txid, randomOutpoint(92).txid
	if !c.set(known, wdk.ResultStatusForTxIDKnown, 0) || !c.set(mined, wdk.ResultStatusForTxIDMined, 1) || !c.hold(held) {
		t.Fatal("cache entries")
	}
	svc.SetStatusOverride(c)
	want := map[string]string{known: "known", mined: "mined", held: "unknown"}
	for txid, status := range want {
		result, err := svc.GetStatusForTxIDs(context.Background(), []string{txid})
		if err != nil || len(result.Results) != 1 || result.Results[0].Status != status {
			t.Fatalf("%s: %+v, %v", status, result, err)
		}
	}
}
