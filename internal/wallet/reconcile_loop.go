package wallet

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// ReconcileConfig is the reconciler's settings: the [wallet] reconcile_*
// keys. A zero field takes its default.
type ReconcileConfig struct {
	MinAge        time.Duration // a pending tx younger than this is not examined
	ConflictDepth int           // D: confirmations a conflicting tx needs
	Batch         int           // pending txs read per cycle
	Lookups       int           // upstream evidence calls per cycle
	Verdicts      int           // toolbox verdicts and rebroadcasts per cycle
	Workers       int           // verdicts applied at a time
	Interval      time.Duration // the cycle cadence once the wallet is settled
}

func (c ReconcileConfig) withDefaults() ReconcileConfig {
	pick := func(v, d int) int {
		if v <= 0 {
			return d
		}
		return v
	}
	if c.MinAge <= 0 {
		c.MinAge = time.Hour
	}
	if c.Interval <= 0 {
		c.Interval = 5 * time.Minute
	}
	c.ConflictDepth = pick(c.ConflictDepth, 6)
	c.Batch = pick(c.Batch, 100)
	c.Lookups = pick(c.Lookups, 50)
	c.Verdicts = pick(c.Verdicts, 200)
	c.Workers = pick(c.Workers, 4)
	return c
}

const (
	reconcileLookupPace  = time.Second      // the least gap between two upstream lookups
	reconcileBusyPause   = 2 * time.Second  // between cycles while the wallet is not settled
	reconcileFaultBase   = 30 * time.Second // the first wait after a failed cycle
	reconcileFaultMax    = 30 * time.Minute
	reconcileFirstScanAt = 10 * time.Minute // the longest wait for the first scan
)

// ReconcileSnapshot is the reconciler's published state.
//
// Settled is true once a pass this process ran from the first pending row
// ended having failed no transaction, with every row it examined settled:
// young, terminal, completed, seen, spent by itself, waiting on a pending
// wallet parent, verified unspent with no sighting (row 9), or stuck. A row
// stays unsettled when it is an error (a lookup fault, an unreadable stored
// transaction or dead record, a contradiction, a verdict the toolbox did not
// apply), too wide for the lookup budget, or waiting for its conflict's
// depth. A pass resumed from an earlier process's cursor never settles, so
// the first pass after a restart is followed by a full one. A failure in the
// running pass clears Settled at once.
//
// Stuck counts the rows of the last pass left unsettled on three full passes
// in a row spanning six hours (reconcile_pass.go): they no longer keep the
// wallet unsettled, unless there are more than 16. LastPassUnsettled counts
// the last pass's unsettled rows, stuck ones included. Backlog estimates the
// pending rows to examine before the wallet can be settled: 0 when Settled.
//
// The failed-transaction backfill (reconcile_backfill.go) runs its own passes
// by the same rules: Settled also needs its last pass settled, and a dead
// record written by either clears Settled at once. BackfillUnsettled and
// BackfillStuck are its last pass's. Stranded is the gauge of distinct
// stranded coins (reconcile_stranded.go).
type ReconcileSnapshot struct {
	Enabled           bool            `json:"enabled"`
	Settled           bool            `json:"settled"`
	Backlog           int64           `json:"backlog"`
	Stuck             int             `json:"stuck"`
	LastPassUnsettled int             `json:"last_pass_unsettled"`
	PassesCompleted   uint64          `json:"passes_completed"`
	BackfillUnsettled int             `json:"backfill_unsettled"`
	BackfillStuck     int             `json:"backfill_stuck"`
	BackfillPasses    uint64          `json:"backfill_passes"`
	Stranded          int64           `json:"stranded"`
	LastCycleAt       time.Time       `json:"last_cycle_at"`
	LastCycleFailed   bool            `json:"last_cycle_failed"`
	Cycles            uint64          `json:"cycles"`
	Cycle             ReconcileCounts `json:"cycle"`
	Totals            ReconcileCounts `json:"totals"`
}

// RepairActive reports whether the wallet is not yet known to agree with the
// chain: the reconciler is running and the wallet is not settled, or its
// last cycle failed. It turns false once a full pass since boot completes
// with no unsettled row apart from stuck ones and no dead verdict left to
// apply. A disabled reconciler is never active.
func (s ReconcileSnapshot) RepairActive() bool {
	return s.Enabled && (!s.Settled || s.Backlog > 0 || s.LastCycleFailed)
}

// Reconciler checks the wallet's pending transactions against the chain,
// completes the mined ones and fails the ones proven dead (reconcile_*.go).
type Reconciler struct {
	store    reconcileStore
	services *AnvilServices
	spends   SpendChecker
	cfg      ReconcileConfig
	cache    *reconcileVerdictCache
	backoff  *reconcileBackoff
	lines    *reconcileLineCounter
	logger   *slog.Logger // the reconciler's own lines: not counted
	pace     time.Duration
	now      func() time.Time
	tips     func(chan uint32) func()

	mu     sync.Mutex
	onDead DeadTxHandler
	snap   ReconcileSnapshot
	faults int
	pass   reconcilePass
	fill   reconcilePass // the backfill's passes
	// mainSettled and fillSettled are whether each pass last settled.
	mainSettled, fillSettled bool

	logged reconcileLogged // the loop goroutine's only
	// The cycle goroutine's only: the bad stored proofs counted so far, and
	// the dead records written, as a generation (reconcile_backfill.go).
	badSeen   uint64
	recordGen uint64
}

func newReconciler(store reconcileStore, services *AnvilServices, spends SpendChecker, cfg ReconcileConfig, lines *reconcileLineCounter, logger *slog.Logger) *Reconciler {
	cfg = cfg.withDefaults()
	if logger == nil {
		logger = slog.Default()
	}
	return &Reconciler{
		store: store, services: services, spends: spends, cfg: cfg,
		// A cycle sets at most one entry per row it examines, after a reset.
		cache: newReconcileVerdictCache(cfg.Batch + cfg.Workers), backoff: newReconcileBackoff(),
		lines: lines, logger: logger, pace: reconcileLookupPace, now: time.Now,
		snap: ReconcileSnapshot{Enabled: true},
	}
}

func (r *Reconciler) deadHandler() DeadTxHandler {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.onDead
}

func (r *Reconciler) setDeadHandler(h DeadTxHandler) {
	r.mu.Lock()
	r.onDead = h
	r.mu.Unlock()
}

// Snapshot returns the published state.
func (r *Reconciler) Snapshot() ReconcileSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snap
}

// run waits for the first scan (bounded), then runs a cycle at once, after
// every new header tip, every interval, and back to back with a short pause
// while the wallet is not settled. A failed cycle backs off, and tips do
// not cut the backoff short.
func (r *Reconciler) run(ctx context.Context, scanned <-chan struct{}) {
	if scanned != nil {
		wait := time.NewTimer(reconcileFirstScanAt)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-scanned:
		case <-wait.C:
		}
		wait.Stop()
	}
	tips := make(chan uint32, 1)
	if r.tips != nil {
		defer r.tips(tips)()
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	var holdUntil time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-tips:
			if r.now().Before(holdUntil) {
				continue
			}
		}
		wait, failed := r.cycle(ctx)
		holdUntil = time.Time{}
		if failed {
			holdUntil = r.now().Add(wait)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
	}
}

// cycle runs one cycle, publishes its outcome and logs its counts, and
// returns the wait before the next one: the backoff after a failed cycle;
// the interval once the wallet is settled, and after a pass that left rows
// unsettled (they wait for the next pass, not for a busy loop); otherwise
// the short busy pause.
func (r *Reconciler) cycle(ctx context.Context) (time.Duration, bool) {
	outcome, err := r.safeCycle(ctx)
	if ctx.Err() != nil {
		return r.cfg.Interval, false
	}
	snap := r.publish(outcome, err)
	if err == nil {
		err = outcome.fillErr
	}
	counts := snap.Cycle
	// Counts only (I6): never a txid, an amount or an address.
	r.logger.Log(context.Background(), r.cycleLevel(outcome, snap, err), "wallet reconcile cycle",
		"examined", counts.Examined, "mined", counts.Mined,
		"failed_conflict", counts.FailedConflict, "failed_ancestry", counts.FailedAncestry,
		"waiting_shallow", counts.WaitingShallow, "seen", counts.Seen, "unknown", counts.Unknown,
		"errors", counts.Errors, "relinquished", counts.Relinquished,
		"relinquish_waiting", counts.RelinquishWaiting, "backlog", counts.Backlog,
		"stranded", snap.Stranded, "stranded_new", counts.Stranded, "self", counts.Self,
		"waiting_parent", counts.WaitingParent, "waiting_failed_parent", counts.WaitingFailedParent,
		"malleated", counts.Malleated, "contradictions", counts.Contradictions, "swept", counts.Swept,
		"swept_accepted", counts.SweptAccepted, "swept_refused", counts.SweptRefused,
		"backfill_examined", counts.BackfillExamined, "backfill_proven", counts.BackfillProven,
		"backfill_errors", counts.BackfillErrors,
		"failed_unproven", counts.FailedUnproven, "failed_live", counts.FailedLive, "bad_proof", counts.BadProof,
		"young", counts.Young, "too_wide", counts.TooWide, "handler_panics", counts.HandlerPanics,
		"lookups", counts.Lookups, "toolbox_lines", counts.ToolboxLines,
		"settled", snap.Settled, "stuck", snap.Stuck, "last_pass_unsettled", snap.LastPassUnsettled,
		"passes", snap.PassesCompleted, "backfill_unsettled", snap.BackfillUnsettled,
		"backfill_stuck", snap.BackfillStuck, "backfill_passes", snap.BackfillPasses, "cycle_failed", err != nil)
	if err != nil {
		return min(reconcileFaultBase<<min(r.faultCount()-1, 6), reconcileFaultMax), true
	}
	// Each pass is idle once settled, or once it ended with rows left
	// unsettled: they wait for the next pass, not for a busy loop.
	fill := outcome.fill
	mainIdle := r.mainSettled || outcome.ended && snap.LastPassUnsettled > 0
	fillIdle := r.fillSettled || fill != nil && fill.ended && snap.BackfillUnsettled > 0
	if mainIdle && fillIdle {
		return r.cfg.Interval, false
	}
	return reconcileBusyPause, false
}

// safeCycle contains a panic in a cycle: it counts as a failed cycle.
func (r *Reconciler) safeCycle(ctx context.Context) (outcome cycleOutcome, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = errors.New("wallet reconcile cycle panicked")
		}
	}()
	return r.runCycle(ctx)
}

func (r *Reconciler) faultCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(r.faults, 1)
}

// publish folds one cycle's outcome into the snapshot. A failed cycle's
// outcome is dropped: its rows are examined again.
func (r *Reconciler) publish(outcome cycleOutcome, err error) ReconcileSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &r.snap
	s.Cycles++
	s.LastCycleAt = r.now()
	counts := outcome.counts
	if err != nil {
		r.faults++
		s.LastCycleFailed = true
		counts.Backlog = s.Backlog
		s.Cycle = counts
		s.Totals.add(counts)
		return *s
	}
	// The pending pass is folded in even when the backfill then failed: its
	// part of the cycle completed. The cycle still counts as failed.
	if outcome.fillErr != nil {
		r.faults++
		s.LastCycleFailed = true
	} else {
		r.faults = 0
		s.LastCycleFailed = false
	}
	r.pass.note(outcome)
	if outcome.ended {
		r.mainSettled, s.LastPassUnsettled, s.Stuck = r.pass.end(r.now(), outcome.endedDirty)
		s.PassesCompleted++
	}
	if outcome.dirty {
		r.mainSettled = false
	}
	if fill := outcome.fill; fill != nil {
		r.fill.note(*fill)
		if fill.ended {
			r.fillSettled, s.BackfillUnsettled, s.BackfillStuck = r.fill.end(r.now(), fill.endedDirty)
			s.BackfillPasses++
		}
		if fill.dirty {
			r.fillSettled = false
		}
	}
	if outcome.recorded {
		r.mainSettled, r.fillSettled = false, false
	}
	if outcome.strandedOK {
		s.Stranded = outcome.stranded
	}
	s.Settled = r.mainSettled && r.fillSettled
	switch {
	case r.mainSettled:
		s.Backlog = 0
	case outcome.ended:
		// The next pass examines the whole scope.
		s.Backlog = outcome.total
	case r.pass.canSettle(outcome.dirty):
		s.Backlog = outcome.remaining
	default:
		// The pass now running is followed by another full pass.
		s.Backlog = outcome.remaining + outcome.total
	}
	counts.Backlog = s.Backlog
	s.Cycle = counts
	s.Totals.add(counts)
	return *s
}
