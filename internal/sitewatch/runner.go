package sitewatch

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/doctor"
)

const (
	bootDelay      = 2 * time.Minute
	requestTimeout = 15 * time.Second
	passRequests   = 2000
)

// ResolveVersion reads a relative sequence, with -1 selecting the latest.
type ResolveVersion func(context.Context, string, int) (content.VersionLocation, error)

type RunnerConfig struct {
	Interval time.Duration
	Resolve  ResolveVersion
	Logger   *slog.Logger
	// Deliver reads the row when ready to evaluate it.
	Deliver func(context.Context, func() doctor.Result)
}

type Runner struct {
	*Store
	cfg     RunnerConfig
	passMu  sync.Mutex
	details atomic.Pointer[map[string]versionDetails]
	// Both evaluation paths sample the same immutable store view.
	rowSnapshot func() []Version

	// One latest slot per site and one history slot bound pinned provider
	// calls to N+1 (at most 17), even when providers ignore their deadlines.
	latestInFlight  map[string]chan struct{}
	historyInFlight chan struct{}

	deliveryMu   sync.Mutex
	deliveries   map[string]context.Context
	deliveryDone chan struct{}

	lastPass atomic.Pointer[passStatus]
}

type passStatus struct {
	at       time.Time
	complete bool
}

func NewRunner(store *Store, cfg RunnerConfig) *Runner {
	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	r := &Runner{Store: store, cfg: cfg, historyInFlight: make(chan struct{}, 1),
		latestInFlight: make(map[string]chan struct{}, len(store.names)),
		rowSnapshot:    func() []Version { return store.view.Load().versions }}
	for _, name := range store.names {
		r.latestInFlight[name] = make(chan struct{}, 1)
	}
	r.details.Store(&map[string]versionDetails{})
	return r
}

// Run starts observations after the boot delay. A timer tick does not start
// another pass while one is running.
func (r *Runner) Run(ctx context.Context) {
	if len(r.names) == 0 {
		return
	}
	timer := time.NewTimer(bootDelay)
	defer timer.Stop()
	defer r.waitForDelivery()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			r.Pass(ctx)
			timer.Reset(r.cfg.Interval)
		}
	}
}

type passBudget struct {
	requests int
}

func (b *passBudget) available(ctx context.Context) bool {
	return ctx.Err() == nil && b.requests < passRequests
}

func (b *passBudget) take(ctx context.Context) bool {
	if !b.available(ctx) {
		return false
	}
	b.requests++
	return true
}

func (r *Runner) Pass(parent context.Context) {
	if !r.passMu.TryLock() {
		return
	}
	defer r.passMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, r.cfg.Interval/2)
	defer cancel()
	pass := passStatus{at: r.now().UTC()}
	defer func() { r.lastPass.Store(&pass) }()
	if ctx.Err() != nil {
		return
	}
	if err := r.Retry(); err != nil {
		r.cfg.Logger.Warn("sitewatch state_unwritten")
	}
	budget := &passBudget{}
	pass.complete = r.readLatest(ctx, parent, budget, r.view.Load().versions)

	// Latest observations are already visible. Spend the remaining budget
	// on the advisory history in site order.
	for _, site := range r.view.Load().versions {
		if !budget.available(ctx) {
			pass.complete = false
			break
		}
		details := (*r.details.Load())[site.Name]
		if site.read.available && !details.historyComplete() {
			details = r.readHistory(ctx, budget, site, details)
			r.publishDetails(site.Name, details)
			pass.complete = pass.complete && details.historyComplete()
		}
	}
}

// Pass holds passMu for every update. Readers can retain the prior map and
// its history sets while the pass publishes the next complete entry.
func (r *Runner) publishDetails(name string, details versionDetails) {
	next := maps.Clone(*r.details.Load())
	next[name] = details
	r.details.Store(&next)
}

// DoctorResults is a snapshot read. The state comes directly from the store
// so an ack or receipt can be reflected between runner passes.
func (r *Runner) DoctorResults() []doctor.Result {
	versions := r.rowSnapshot()
	rows := make([]doctor.Result, 0, len(versions))
	for _, version := range versions {
		rows = append(rows, versionRow(version))
	}
	return rows
}

// StatusSnapshot reads the operator's version rows and the last pass outcome
// without waiting for network reads or a write to disk.
func (r *Runner) StatusSnapshot() ([]Version, time.Time, bool) {
	pass := r.lastPass.Load()
	versions := slices.Clone(r.rowSnapshot())
	for i := range versions {
		version := &versions[i]
		row := versionRow(*version)
		if row.Status == doctor.StatusSkipped {
			version.State = Unavailable
		}
		version.Code = row.Code
		version.Unacked = slices.Clone(version.Unacked)
	}
	if pass == nil {
		return versions, time.Time{}, false
	}
	return versions, pass.at, pass.complete
}

func versionRow(version Version) doctor.Result {
	if version.read.failure != "" && version.State != New && version.State != Reset {
		return doctor.WatchSiteVersion(version.Name, string(Unavailable), doctor.AlertKey("site", version.Name),
			version.Epoch, len(version.Unacked), false, version.read.failure)
	}
	pending := version.State != Unavailable && version.read.pending
	return doctor.WatchSiteVersion(version.Name, string(version.State), version.AlertKey, version.Epoch,
		len(version.Unacked), pending, version.Code)
}
