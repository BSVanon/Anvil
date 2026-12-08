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

// ReconcileCounts is one cycle's counts, or their running totals. It holds
// counts only: no txid, amount or address.
type ReconcileCounts struct {
	Examined       int   `json:"examined"`
	Mined          int   `json:"mined"`
	FailedConflict int   `json:"failed_conflict"`
	FailedAncestry int   `json:"failed_ancestry"`
	WaitingShallow int   `json:"waiting_shallow"`
	Seen           int   `json:"seen"`
	Unknown        int   `json:"unknown"`
	Errors         int   `json:"errors"`
	Relinquished   int   `json:"relinquished"`
	Backlog        int64 `json:"backlog"`
	Stranded       int   `json:"stranded"`
	Self           int   `json:"self"`
	WaitingParent  int   `json:"waiting_parent"`
	Contradictions int   `json:"contradictions"`
	Swept          int   `json:"swept"` // re-posts walked and answered: accepted plus refused
	SweptAccepted  int   `json:"swept_accepted"`
	SweptRefused   int   `json:"swept_refused"`
	Young          int   `json:"young"`
	Terminal       int   `json:"terminal"`
	TooWide        int   `json:"too_wide"` // rows needing more lookups than a whole cycle's budget
	HandlerPanics  int   `json:"handler_panics"`
	Lookups        int   `json:"lookups"`
	ToolboxLines   int64 `json:"toolbox_lines"`
}

func (t *ReconcileCounts) add(c ReconcileCounts) {
	t.Examined += c.Examined
	t.Mined += c.Mined
	t.FailedConflict += c.FailedConflict
	t.FailedAncestry += c.FailedAncestry
	t.WaitingShallow += c.WaitingShallow
	t.Seen += c.Seen
	t.Unknown += c.Unknown
	t.Errors += c.Errors
	t.Relinquished += c.Relinquished
	t.Stranded += c.Stranded
	t.Self += c.Self
	t.WaitingParent += c.WaitingParent
	t.Contradictions += c.Contradictions
	t.Swept += c.Swept
	t.SweptAccepted += c.SweptAccepted
	t.SweptRefused += c.SweptRefused
	t.Young += c.Young
	t.Terminal += c.Terminal
	t.TooWide += c.TooWide
	t.HandlerPanics += c.HandlerPanics
	t.Lookups += c.Lookups
	t.ToolboxLines += c.ToolboxLines
	t.Backlog = c.Backlog
}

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
type ReconcileSnapshot struct {
	Enabled           bool            `json:"enabled"`
	Settled           bool            `json:"settled"`
	Backlog           int64           `json:"backlog"`
	Stuck             int             `json:"stuck"`
	LastPassUnsettled int             `json:"last_pass_unsettled"`
	PassesCompleted   uint64          `json:"passes_completed"`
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

	logged reconcileLogged // the loop goroutine's only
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
	counts := snap.Cycle
	// Counts only (I6): never a txid, an amount or an address.
	r.logger.Log(context.Background(), r.cycleLevel(outcome, snap, err), "wallet reconcile cycle",
		"examined", counts.Examined, "mined", counts.Mined,
		"failed_conflict", counts.FailedConflict, "failed_ancestry", counts.FailedAncestry,
		"waiting_shallow", counts.WaitingShallow, "seen", counts.Seen, "unknown", counts.Unknown,
		"errors", counts.Errors, "relinquished", counts.Relinquished, "backlog", counts.Backlog,
		"stranded", counts.Stranded, "self", counts.Self, "waiting_parent", counts.WaitingParent,
		"contradictions", counts.Contradictions, "swept", counts.Swept,
		"swept_accepted", counts.SweptAccepted, "swept_refused", counts.SweptRefused,
		"young", counts.Young, "too_wide", counts.TooWide, "handler_panics", counts.HandlerPanics,
		"lookups", counts.Lookups, "toolbox_lines", counts.ToolboxLines,
		"settled", snap.Settled, "stuck", snap.Stuck, "last_pass_unsettled", snap.LastPassUnsettled,
		"passes", snap.PassesCompleted, "cycle_failed", err != nil)
	switch {
	case err != nil:
		return min(reconcileFaultBase<<min(r.faultCount()-1, 6), reconcileFaultMax), true
	case snap.Settled, outcome.ended && snap.LastPassUnsettled > 0:
		return r.cfg.Interval, false
	default:
		return reconcileBusyPause, false
	}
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
	r.faults = 0
	s.LastCycleFailed = false
	r.pass.note(outcome)
	if outcome.ended {
		s.Settled, s.LastPassUnsettled, s.Stuck = r.pass.end(r.now(), outcome.endedDirty)
		s.PassesCompleted++
	}
	if outcome.dirty {
		s.Settled = false
	}
	switch {
	case s.Settled:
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
