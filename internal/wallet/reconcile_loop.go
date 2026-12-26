package wallet

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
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
// the last pass's unsettled rows, stuck ones included.
//
// The failed-transaction backfill (reconcile_backfill.go) runs its own passes
// by the same rules: Settled also needs its last pass settled, and a dead
// record written by either clears Settled at once. BackfillUnsettled and
// BackfillStuck are its last pass's. Backlog estimates the rows both passes
// still have to examine before the wallet can be settled, the pending pass's
// plus the backfill's: 0 when Settled. Stranded is the gauge of distinct
// stranded coins (reconcile_stranded.go).
//
// With a header store, the reorg handling (reconcile_reorg.go) runs its own
// pass by the same rules too: Settled also needs its last pass settled and
// the stored proofs checked up to the tip, with no refused reorg.
// ReorgUnsettled and ReorgStuck are its last pass's; its rows are not in
// Backlog.
//
// PassesCompleted counts every pass: from the process's start, or after a
// restart that restored the settled marker, from the count that marker held.
// RepairPasses only the passes
// completed since the repair last became active (RepairActive went from
// false to true), and is 0 while the repair is not active.
//
// BackfillTerminal counts the failed transactions the backfill holds as
// terminal (reconcile_terminal.go), over its last full pass: they are
// skipped, not examined. BackfillOutstanding is BackfillBacklog without
// them, and Outstanding is Backlog without them: the rows repair still has
// to examine. Both are estimates, kept from the last full pass's count
// across a restart; Backlog and BackfillBacklog keep their meaning.
type ReconcileSnapshot struct {
	Enabled                bool            `json:"enabled"`
	Settled                bool            `json:"settled"`
	Backlog                int64           `json:"backlog"`
	Stuck                  int             `json:"stuck"`
	LastPassUnsettled      int             `json:"last_pass_unsettled"`
	PassesCompleted        uint64          `json:"passes_completed"`
	RepairPasses           uint64          `json:"repair_passes"`
	BackfillUnsettled      int             `json:"backfill_unsettled"`
	BackfillStuck          int             `json:"backfill_stuck"`
	BackfillPasses         uint64          `json:"backfill_passes"`
	BackfillBacklog        int64           `json:"backfill_backlog"`
	ReorgUnsettled         int             `json:"reorg_unsettled"`
	ReorgStuck             int             `json:"reorg_stuck"`
	Stranded               int64           `json:"stranded"`
	LastCycleAt            time.Time       `json:"last_cycle_at"`
	LastCycleFailed        bool            `json:"last_cycle_failed"`
	Cycles                 uint64          `json:"cycles"`
	Cycle                  ReconcileCounts `json:"cycle"`
	Totals                 ReconcileCounts `json:"totals"`
	RecheckingAfterRestart bool            `json:"rechecking_after_restart"`
	Outstanding            int64           `json:"outstanding"`
	BackfillOutstanding    int64           `json:"backfill_outstanding"`
	BackfillTerminal       int64           `json:"backfill_terminal"`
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
	// reorgs and reorgStore are set only with a header store
	// (StartReconcile): the reorg feed and the toolbox calls behind the reorg
	// handling (reconcile_reorg.go), which is off without them.
	reorgs     func(chan headers.ReorgNotice) func()
	reorgStore reorgStore

	mu     sync.Mutex
	onDead DeadTxHandler
	snap   ReconcileSnapshot
	faults int
	pass   reconcilePass
	fill   reconcilePass // the backfill's passes
	// mainSettled and fillSettled are whether each pass last settled.
	mainSettled, fillSettled bool
	fillBacklog              int64  // the backfill's last backlog estimate
	repairBase               uint64 // PassesCompleted when the repair was last not active
	reorgPass                reconcilePass
	// reorgSettled is whether the reorg pass last settled, reorgCaught
	// whether the last cycle checked the stored proofs up to the tip clean.
	reorgSettled, reorgCaught bool

	// fillTerminal and fillOutstanding are the backfill's terminal count and
	// its backlog without them (reconcile_terminal_tally.go).
	fillTerminal, fillOutstanding int64

	logged reconcileLogged // the loop goroutine's only
	// The cycle goroutine's only: the bad stored proofs and dropped holds
	// counted so far, the dead records written, as a generation
	// (reconcile_backfill.go), the queued reorgs, when the next reorg pass is
	// due (set only as a cycle's outcome is published), and whether the
	// last cycle ran any reorg step (reconcile_reorg.go).
	badSeen   uint64
	dropSeen  uint64
	recordGen uint64
	feed      reorgFeed
	reorgNext time.Time
	reorgWork bool
	// The backfill's terminal tally, the cycle goroutine's only: its running
	// pass's, its last pass's (an estimate, for display), the count last
	// stored, whether that is known (read back or written), and whether the
	// running pass began in this process (reconcile_terminal_tally.go).
	termRun, termLast, termSaved int64
	termRead, termFull           bool

	persistence *reconcilePersistence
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
	snap := r.snap
	if snap.Settled && r.persistence != nil && r.persistence.writesInFlight() != 0 {
		snap.Settled = false
	}
	return snap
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
	reorgs := make(chan headers.ReorgNotice, reconcileReorgQueue)
	if r.reorgs != nil {
		defer r.reorgs(reorgs)()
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
		case notice := <-reorgs:
			r.queueReorg(notice)
			if r.now().Before(holdUntil) {
				continue
			}
		}
		for queued := true; queued; {
			select {
			case notice := <-reorgs:
				r.queueReorg(notice)
			default:
				queued = false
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
	r.checkPersistedGeneration(ctx)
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
		"backfill_errors", counts.BackfillErrors, "backfill_terminal_skipped", counts.BackfillTerminalSkipped,
		"backfill_terminal_marked", counts.BackfillTerminalMarked, "backfill_terminal_dropped", counts.BackfillTerminalDropped,
		"failed_unproven", counts.FailedUnproven, "failed_live", counts.FailedLive, "bad_proof", counts.BadProof,
		"young", counts.Young, "too_wide", counts.TooWide, "lookup_short", counts.LookupShort,
		"conflict_moved", counts.ConflictMoved, "reorg_examined", counts.ReorgExamined,
		"reorg_blocks", counts.ReorgBlocks, "reorg_refused", counts.ReorgRefused,
		"reorg_unsettled", snap.ReorgUnsettled, "reorg_stuck", snap.ReorgStuck,
		"handler_panics", counts.HandlerPanics, "holds_dropped", counts.HoldsDropped,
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
	r.mu.Lock()
	mainSettled, fillSettled := r.mainSettled, r.fillSettled
	r.mu.Unlock()
	mainIdle := mainSettled || outcome.ended && snap.LastPassUnsettled > 0
	fillIdle := fillSettled || fill != nil && fill.ended && snap.BackfillUnsettled > 0
	// The reorg handling is idle with no pass mid-way and its check at the
	// tip, or refused: a refused check waits for the interval.
	reorg := outcome.reorg
	reorgIdle := r.reorgStore == nil || (reorg == nil || reorg.ended) && (outcome.reorgCaught || outcome.reorgRefused)
	if mainIdle && fillIdle && reorgIdle {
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
