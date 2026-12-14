package gateway

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/sitesfile"
)

// Content index bounds and cadence. docs/operator/content-serving.md
// carries the same numbers for operators.
const (
	// indexMaxOrigins caps the allowed origins the index covers, taken in
	// the order SetOrigins lists them; any past it are refused.
	indexMaxOrigins = 1000
	// indexMaxOutpoints caps the outpoints the index holds, across every
	// origin's scope. Each scope has its own configured outpoint limit.
	indexMaxOutpoints = 200_000
	// indexWorkers is how many scope scans run at once.
	indexWorkers = 2
	// indexTick is how often the builder looks for work it has not been
	// woken for; indexVersionPoll how often each origin's latest version is
	// read again; indexWakeGap the least time between two rebuilds a burst
	// of finished scans asks for.
	indexTick        = 5 * time.Second
	indexVersionPoll = 30 * time.Second
	indexWakeGap     = 500 * time.Millisecond
	// An incomplete scan (a fetch failed, or the scan timed out) is tried
	// again after indexRetryMin, doubling each time up to indexRetryMax.
	indexRetryMin = time.Minute
	indexRetryMax = time.Hour
)

// ScopeIndexConfig constructs a ScopeIndex.
type ScopeIndexConfig struct {
	// Content must be the node's content server (srv.ContentServer()), the
	// same fetch and cache the gateway's sites scan through.
	Content contentFetcher
	// Versions is the node's version tracker, or nil (DefaultVersions{}):
	// an origin's scope is rooted at its latest version and, when Versions
	// keeps a history, at its earlier ones.
	Versions         Versions
	Logger           *slog.Logger
	MaxOrigins       int
	MaxOutpoints     int
	PollInterval     time.Duration
	ScopeScanTimeout time.Duration
	ScopeRetryTTL    time.Duration
	ScopeLimits      ScopeLimits
	RootExpander     RootExpander
	Counters         *Counters

	// Zero values below are the defaults above; tests shrink them.
	maxOrigins, maxOutpoints, workers int
	tick, versionPoll, wakeGap        time.Duration
}

// ScopeIndex is a "scoped" node's precomputed union of every allowed
// origin's content scope — the same scope a gateway site is served by
// (scanScope, through a scopeCache), each rooted at the origin, its latest
// version and its earlier versions, plus the /content/ outpoints they
// reference. internal/content consults it on every /content request.
//
// Nothing on the request path ever scans: Has, HasOrigin and Status only
// read an immutable view the background builder (Run) swaps in. Run reads
// each allowed origin's latest version, admits the origin and its versions
// at once, scans its scope on a small worker pool, and rebuilds the view.
// It does so again when SetOrigins changes the list, when an origin's
// latest version changes, and, with backoff, after an incomplete scan.
type ScopeIndex struct {
	scope    *scopeCache
	versions Versions
	logger   *slog.Logger
	now      func() time.Time
	cfg      ScopeIndexConfig

	kick chan struct{}
	jobs chan indexJob

	mu      sync.Mutex
	want    []string // allowed origins: valid, unique, in order, at most maxOrigins
	cut     int      // origins listed past maxOrigins
	entries map[string]*indexEntry
	pins    map[string]sitesfile.Pin
	limits  map[string]ScopeLimits
	stored  int       // outpoints held across entries (fit)
	dirty   bool      // the view is out of date
	warned  time.Time // when a latest-version failure was last logged

	view  atomic.Pointer[indexView]
	scans atomic.Int64
}

var _ content.ScopeIndex = (*ScopeIndex)(nil)

type indexJob struct {
	origin, latest string
	limits         ScopeLimits
}

// indexEntry is one allowed origin's state. It is admitted whole (its
// roots and its scan's set) or, capped, not at all.
type indexEntry struct {
	latest     string       // its latest version as last read; "" before the first read
	rooted     bool         // roots reached latest (the history did)
	roots      []string     // origin, latest and earlier versions: admitted before any scan
	result     *scopeResult // the last scan accepted, for scannedFor
	scannedFor string
	// resultRoots are the roots result was scanned with, or nil when they
	// are not known (the history had not yet reached scannedFor): what
	// decides whether result may stay published past a new latest version.
	resultRoots  []string
	queued       string      // the latest a scan is queued or running for
	queuedLimits ScopeLimits // limits carried by that queued scan
	capped       bool        // refused: what it holds would not fit under maxOutpoints
	held         int         // len(roots) + len(result.set), counted in stored
	nextPoll     time.Time
	retryAt      time.Time
	retry        time.Duration
}

// indexView is what the request path reads.
type indexView struct {
	outpoints map[string]struct{}
	origins   map[string]struct{}
	status    content.IndexStatus
}

// NewScopeIndex builds an index covering no origins yet: until SetOrigins
// and Run's first round, it admits nothing and reports itself warming.
func NewScopeIndex(cfg ScopeIndexConfig) *ScopeIndex {
	if cfg.Versions == nil {
		cfg.Versions = DefaultVersions{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxOrigins > 0 {
		cfg.maxOrigins = cfg.MaxOrigins
	}
	if cfg.MaxOutpoints > 0 {
		cfg.maxOutpoints = cfg.MaxOutpoints
	}
	if cfg.PollInterval > 0 {
		cfg.versionPoll = cfg.PollInterval
	}
	setDefault(&cfg.maxOrigins, indexMaxOrigins)
	setDefault(&cfg.maxOutpoints, indexMaxOutpoints)
	setDefault(&cfg.workers, indexWorkers)
	setDefault(&cfg.tick, indexTick)
	setDefault(&cfg.versionPoll, indexVersionPoll)
	setDefault(&cfg.wakeGap, indexWakeGap)
	scope := newScopeCacheWithOptions(cfg.Content, cfg.ScopeScanTimeout, cfg.ScopeRetryTTL)
	scope.limits = normalizeScopeLimits(cfg.ScopeLimits)
	scope.rootExpander, scope.logger, scope.counters = cfg.RootExpander, cfg.Logger, cfg.Counters
	x := &ScopeIndex{
		scope: scope, versions: cfg.Versions, logger: cfg.Logger, now: time.Now, cfg: cfg,
		kick: make(chan struct{}, 1), jobs: make(chan indexJob, cfg.maxOrigins), entries: make(map[string]*indexEntry),
		dirty:  true, // Run's first round publishes a view even for no origins
		pins:   make(map[string]sitesfile.Pin),
		limits: make(map[string]ScopeLimits),
	}
	if h, ok := cfg.Versions.(versionHistory); ok {
		x.scope.history = h.History
	}
	if resolver, ok := cfg.Versions.(content.VersionResolver); ok {
		x.scope.resolver = resolver
	}
	x.scope.now = func() time.Time { return x.now() }
	x.view.Store(&indexView{status: content.IndexStatus{OutpointsCap: cfg.maxOutpoints}}) // warming: nothing built yet
	return x
}

// SetPins replaces the selectors used for site-scope publication. A changed
// selector immediately drops the old published scope and rebuilds from the
// pinned version, so content introduced after a hold cannot remain reachable.
func (x *ScopeIndex) SetPins(pins map[string]sitesfile.Pin) {
	next := make(map[string]sitesfile.Pin, len(pins))
	for origin, pin := range pins {
		if pin.Kind != "" {
			next[origin] = pin
		}
	}
	x.mu.Lock()
	changedOrigins := make(map[string]struct{})
	for origin, pin := range x.pins {
		if next[origin] != pin {
			changedOrigins[origin] = struct{}{}
		}
	}
	for origin, pin := range next {
		if x.pins[origin] != pin {
			changedOrigins[origin] = struct{}{}
		}
	}
	changed := len(changedOrigins) != 0
	if changed {
		x.pins = next
		for origin := range changedOrigins {
			entry := x.entries[origin]
			if entry == nil {
				continue
			}
			x.stored -= entry.held
			delete(x.entries, origin)
			x.scope.forget(origin)
		}
		x.dirty = true
		x.publish()
	}
	x.mu.Unlock()
	if changed {
		x.wake()
	}
}

func (x *ScopeIndex) pinFor(origin string) sitesfile.Pin {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.pins[origin]
}

// SetLimits replaces per-origin scope-walk limits and rebuilds changed scopes.
func (x *ScopeIndex) SetLimits(limits map[string]ScopeLimits) {
	next := make(map[string]ScopeLimits, len(limits))
	for origin, value := range limits {
		next[origin] = normalizeScopeLimits(value)
	}
	x.mu.Lock()
	changedOrigins := make(map[string]struct{})
	for origin, value := range x.limits {
		if next[origin] != value {
			changedOrigins[origin] = struct{}{}
		}
	}
	for origin, value := range next {
		if x.limits[origin] != value {
			changedOrigins[origin] = struct{}{}
		}
	}
	changed := len(changedOrigins) > 0
	if changed {
		x.limits = next
		for origin := range changedOrigins {
			if entry := x.entries[origin]; entry != nil {
				x.stored -= entry.held
				delete(x.entries, origin)
			}
			x.scope.forget(origin)
		}
		x.dirty = true
		x.publish()
	}
	x.mu.Unlock()
	if changed {
		x.wake()
	}
}

func (x *ScopeIndex) limitsFor(origin string) ScopeLimits {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.limitsForLocked(origin)
}

func (x *ScopeIndex) limitsForLocked(origin string) ScopeLimits {
	if limits, ok := x.limits[origin]; ok {
		return limits
	}
	return x.scope.limits
}

func setDefault[T int | time.Duration](v *T, def T) {
	if *v <= 0 {
		*v = def
	}
}

// Has implements content.ScopeIndex.
func (x *ScopeIndex) Has(outpoint string) bool {
	_, ok := x.view.Load().outpoints[outpoint]
	return ok
}

// HasOrigin implements content.ScopeIndex.
func (x *ScopeIndex) HasOrigin(origin string) bool {
	_, ok := x.view.Load().origins[origin]
	return ok
}

// Status implements content.ScopeIndex.
func (x *ScopeIndex) Status() content.IndexStatus { return x.view.Load().status }

// Scans is how many scope scans the builder has started.
func (x *ScopeIndex) Scans() int64 { return x.scans.Load() }

// SetOrigins replaces the allowed origins, highest priority first: a
// scoped node's [content] allow_origins, then track_origins, then a
// gateway's sites' origins. Entries that are not outpoints and repeats are
// skipped; past indexMaxOrigins they are refused. It records the list,
// publishes a view without the origins it dropped, and wakes the builder;
// the caller's goroutine never scans or fetches.
func (x *ScopeIndex) SetOrigins(origins []string) {
	seen := make(map[string]bool, len(origins))
	var want []string
	cut := 0
	for _, o := range origins {
		n, ok := parseOutpoint(strings.TrimSpace(o))
		if !ok || seen[n] {
			continue
		}
		seen[n] = true
		if len(want) >= x.cfg.maxOrigins {
			cut++
			continue
		}
		want = append(want, n)
	}
	x.mu.Lock()
	changed := !slices.Equal(x.want, want) || x.cut != cut
	x.want, x.cut = want, cut
	if changed {
		// A dropped origin leaves the view now; the builder adds new ones.
		x.rebuild()
		x.dirty = true
	}
	x.mu.Unlock()
	if changed && cut > 0 {
		x.logger.Warn("content index: allowed origins past the cap are refused", "listed", len(want)+cut, "cap", x.cfg.maxOrigins)
	}
	if changed {
		x.wake()
	}
}

func (x *ScopeIndex) wake() {
	select {
	case x.kick <- struct{}{}:
	default:
	}
}

// Run builds and maintains the index until ctx ends.
func (x *ScopeIndex) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for i := 0; i < x.cfg.workers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); x.work(ctx) }()
	}
	defer wg.Wait()
	ticker := time.NewTicker(x.cfg.tick)
	defer ticker.Stop()
	for {
		x.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-x.kick:
			select {
			case <-ctx.Done():
				return
			case <-time.After(x.cfg.wakeGap):
			}
		}
	}
}

// work runs queued scans, one at a time per worker.
func (x *ScopeIndex) work(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-x.jobs:
			x.scans.Add(1)
			x.finish(job, x.scope.scopeWithLimits(ctx, job.origin, job.latest, job.limits))
		}
	}
}
