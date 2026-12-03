// Package counters is the node's persistent traffic counters.
//
// Each counter is a family: one name with a lifetime total and hourly
// buckets. Increments are atomic and never touch the disk; a flusher writes
// the set to LevelDB in the data dir at most once a minute and at a clean
// stop (store.go). 48 completed hourly buckets are kept.
//
// Add never takes a lock. The hour is a monotonic atomic (a clock that
// steps back keeps counting into the current bucket), buckets are tagged
// atomic words in a ring (ring.go), and the flusher reads them without
// stopping writers. A bucket holds 2^40-1 at most and saturates there.
//
// A family never carries a topic, an identity or a peer. That is the
// privacy boundary of this package: the public view (view.go) is family
// totals only, from completed hours only. Earnings families
// ("earnings_sats.<method>") and any family registered with Public false
// are operator-only.
//
// Registering a family. A brick that adds traffic of its own declares it
// once, at package init or at boot:
//
//	var storageBytes = counters.Register(counters.Spec{
//		Name: "storage_bytes_served", Public: true,
//		Help: "bytes of stored objects served",
//	})
//	...
//	storageBytes.Add(uint64(n)) // on the request path: one atomic add
//
// Register is idempotent by name. Public families appear in the public
// /stats traffic block (when the node publishes it). Traffic that came
// through a private peer class must never be counted into a public family:
// give it an operator-only twin (see EnvelopesRelayedPrivate). Values
// stored for a name before it is registered are picked up at registration,
// so a family can be added by a later release without losing history.
// Earnings are recorded with Earn(method, sats), which cannot panic.
package counters

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// HistoryHours is how many completed hourly buckets are kept.
	HistoryHours = 48
	// PublicWindowHours is the span of the public "last 24h" figure.
	PublicWindowHours = 24
	// maxEarningMethods bounds the earnings families a node creates.
	maxEarningMethods = 16
	otherMethod       = "other"
	earningsPrefix    = "earnings_sats."
)

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,63}$`)

// isEarning reports whether a family name is an earnings family. Those are
// operator-only whatever their Spec says.
func isEarning(name string) bool { return strings.HasPrefix(name, earningsPrefix) }

// Spec declares a counter family.
type Spec struct {
	Name   string
	Public bool // shown in the public traffic block (never for earnings)
	Help   string
}

// Counter is one family. Add is safe for concurrent use, lock-free and cheap.
type Counter struct {
	reg    *Registry
	spec   Spec
	total  atomic.Uint64 // lifetime
	fut    atomic.Uint64 // part of total that sits in hours the clock has not reached
	ring   [ringSize]atomic.Uint64
	future map[int64]uint64 // stored hours ahead of the clock (reg.mu)
	flushT uint64           // total at the last flush (reg.flushMu)
}

// Add records n events (or bytes, or sats). A nil counter is a no-op.
func (c *Counter) Add(n uint64) {
	if c == nil || n == 0 {
		return
	}
	h := c.reg.hour()
	// total first: a reader that loads the hour bucket and then total
	// never sees the bucket above total.
	c.total.Add(n)
	c.addAt(h, n)
}

// Inc records one event.
func (c *Counter) Inc() { c.Add(1) }

// Name returns the family name.
func (c *Counter) Name() string { return c.spec.Name }

// Registry holds the families of one node.
type Registry struct {
	now     func() time.Time
	curHour atomic.Int64 // never decreases
	hasFut  atomic.Bool  // some family holds future hours

	mu       sync.RWMutex // families, pending, methods, persist (never taken by Add)
	families map[string]*Counter
	pending  map[string]*stored // loaded from disk, not registered yet
	methods  int                // earnings families created, "other" excluded
	persist  *persister
	hydrated bool // stored state is already merged in (a reopen must not merge it twice)

	flushMu     sync.Mutex // one flush at a time (never taken by Add)
	flushFailed atomic.Bool
}

// stored is the on-disk state of a family that is not registered (yet).
type stored struct {
	total uint64
	hours map[int64]uint64
}

// NewRegistry returns a registry holding the standard families.
func NewRegistry() *Registry { return newRegistry(time.Now) }

// NewRegistryWithClock is NewRegistry reading hours from now, for a caller
// that must control which hour a count lands in.
func NewRegistryWithClock(now func() time.Time) *Registry { return newRegistry(now) }

func newRegistry(now func() time.Time) *Registry {
	r := &Registry{now: now, families: map[string]*Counter{}, pending: map[string]*stored{}}
	r.curHour.Store(hourOf(now()))
	for _, spec := range standardSpecs {
		r.Register(spec)
	}
	return r
}

func hourOf(t time.Time) int64 { return t.Unix() / 3600 }

// hour is the bucket Add counts into: the clock's hour, or the latest hour
// seen when the clock has stepped back. It is a lock-free monotonic max.
func (r *Registry) hour() int64 {
	h := hourOf(r.now())
	for {
		cur := r.curHour.Load()
		if h <= cur {
			return cur
		}
		if r.curHour.CompareAndSwap(cur, h) {
			return h
		}
	}
}

// Register declares a family and returns its counter. A second call with
// the same name returns the same counter. It panics on an invalid name,
// which is a programming error. An earnings family is always operator-only.
func (r *Registry) Register(spec Spec) *Counter {
	if !nameRE.MatchString(spec.Name) {
		panic(fmt.Sprintf("counters: invalid family name %q", spec.Name))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerLocked(spec)
}

// registerLocked is Register with reg.mu held.
func (r *Registry) registerLocked(spec Spec) *Counter {
	if c, ok := r.families[spec.Name]; ok {
		return c
	}
	if isEarning(spec.Name) {
		spec.Public = false
	}
	c := &Counter{reg: r, spec: spec}
	if p, ok := r.pending[spec.Name]; ok {
		c.absorb(p.total, p.hours, r.curHour.Load())
		delete(r.pending, spec.Name)
	}
	r.families[spec.Name] = c
	return c
}

// Counter returns a registered family, or nil.
func (r *Registry) Counter(name string) *Counter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.families[name]
}

// Earn records sats earned through one payment method. Earnings are
// operator-only. It never panics: a method name that is not valid, and any
// method past the bound of maxEarningMethods, is counted as "other".
func (r *Registry) Earn(method string, sats uint64) {
	if sats == 0 {
		return
	}
	r.earningCounter(method).Add(sats)
}

func (r *Registry) earningCounter(method string) *Counter {
	name := earningsPrefix + method
	if !nameRE.MatchString(name) {
		name = earningsPrefix + otherMethod
	}
	if c := r.Counter(name); c != nil {
		return c
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.families[name]; ok {
		return c
	}
	if name != earningsPrefix+otherMethod {
		if r.methods >= maxEarningMethods {
			name = earningsPrefix + otherMethod
			if c, ok := r.families[name]; ok {
				return c
			}
		} else {
			r.methods++
		}
	}
	return r.registerLocked(Spec{Name: name, Help: "sats earned through payment method " + strings.TrimPrefix(name, earningsPrefix)})
}
