package api

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	siteDNSCacheTTL      = 60 * time.Second
	siteDNSFreshInterval = 10 * time.Second
	siteDNSCacheCapacity = 1024
	// siteDNSFlightCapacity caps the refreshes in flight at once, each a
	// goroutine and a map entry. A request for another domain while this many
	// are running is answered at once with the report error "busy".
	siteDNSFlightCapacity = 1024
	// siteDNSReserveTimeout bounds how long a refresh waits for a cache slot.
	siteDNSReserveTimeout = 15 * time.Second
)

// errSiteDNSBusy marks a refresh that could not start or find a cache slot.
var errSiteDNSBusy = errors.New("site dns busy")

// siteDNSFlight is one refresh of one domain, shared by every request that
// asks for the domain while it runs. It runs on its own goroutine, so no
// request owns it: each request waits for it or leaves on its own context.
type siteDNSFlight struct {
	done     chan struct{}
	report   siteDNSReport
	err      error
	lookedUp bool
}

type siteDNSCacheEntry struct {
	report    siteDNSReport
	checked   time.Time
	lastFresh time.Time
	checking  bool
}

type siteDNSCache struct {
	lookup         SiteDNSLookup
	interfaceAddrs func() ([]net.Addr, error)
	now            func() time.Time

	mu      sync.Mutex
	entries map[string]siteDNSCacheEntry
	changed chan struct{}
	flights map[string]*siteDNSFlight
}

func newSiteDNSCache(lookup SiteDNSLookup) *siteDNSCache {
	if lookup == nil {
		lookup = netguard.SystemResolver{}
	}
	return &siteDNSCache{
		lookup: lookup, interfaceAddrs: net.InterfaceAddrs, now: time.Now,
		entries: make(map[string]siteDNSCacheEntry),
		changed: make(chan struct{}),
		flights: make(map[string]*siteDNSFlight),
	}
}

func (c *siteDNSCache) report(ctx context.Context, domain string, apiIPs gateway.APIIPSet, fresh bool) siteDNSReport {
	entry, hit := c.get(domain, fresh, c.now())
	if hit {
		entry.report.Cached = true
		return entry.report
	}

	// Share a refresh across concurrent requests. It runs on its own
	// goroutine and its lookups have their own deadlines, so a disconnected
	// operator, the one who started it included, cannot cancel it for the
	// others, and each request leaves on its own context.
	flight, started := c.joinFlight(domain)
	if flight == nil {
		return c.failedReport(domain, errSiteDNSBusy)
	}
	if started {
		go c.runFlight(flight, domain, apiIPs, fresh)
	}
	select {
	case <-flight.done:
	case <-ctx.Done():
		return c.failedReport(domain, ctx.Err())
	}
	if flight.err != nil {
		return c.failedReport(domain, flight.err)
	}
	report := flight.report
	report.Cached = !(started && flight.lookedUp)
	return report
}

// joinFlight returns the refresh in flight for domain, starting one (and
// reporting started) when there is none. It returns nil when siteDNSFlightCapacity
// refreshes are already running.
func (c *siteDNSCache) joinFlight(domain string) (flight *siteDNSFlight, started bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if flight, ok := c.flights[domain]; ok {
		return flight, false
	}
	if len(c.flights) >= siteDNSFlightCapacity {
		return nil, false
	}
	flight = &siteDNSFlight{done: make(chan struct{})}
	c.flights[domain] = flight
	return flight, true
}

func (c *siteDNSCache) runFlight(flight *siteDNSFlight, domain string, apiIPs gateway.APIIPSet, fresh bool) {
	defer func() {
		if r := recover(); r != nil {
			flight.err = errors.New("site dns refresh failed")
		}
		c.mu.Lock()
		delete(c.flights, domain)
		c.mu.Unlock()
		close(flight.done)
	}()
	if entry, hit := c.get(domain, fresh, c.now()); hit {
		flight.report = entry.report
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), siteDNSReserveTimeout)
	entry, err := c.reserve(ctx, domain, fresh)
	cancel()
	if err != nil {
		flight.err = errSiteDNSBusy
		return
	}
	entry.report = c.resolve(context.Background(), domain, apiIPs)
	entry.checked = c.now()
	entry.checking = false
	entry.report.CheckedAt = entry.checked.UTC().Format(time.RFC3339)
	c.put(domain, entry)
	flight.report, flight.lookedUp = entry.report, true
}

func (c *siteDNSCache) failedReport(domain string, err error) siteDNSReport {
	report := emptySiteDNSReport(domain)
	report.CheckedAt = c.now().UTC().Format(time.RFC3339)
	if errors.Is(err, errSiteDNSBusy) {
		report.Error = "busy"
	} else {
		report.setLookupError(err)
	}
	return report
}

func (c *siteDNSCache) get(domain string, fresh bool, now time.Time) (siteDNSCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[domain]
	if !ok || entry.checked.IsZero() {
		return entry, false
	}
	if fresh {
		return entry, !entry.checking && now.Sub(entry.lastFresh) < siteDNSFreshInterval
	}
	return entry, now.Sub(entry.checked) < siteDNSCacheTTL
}

// Reserve a slot before resolving. A burst of distinct sites cannot evict
// an active refresh or forget a domain's ten-second refresh limit.
func (c *siteDNSCache) reserve(ctx context.Context, domain string, fresh bool) (siteDNSCacheEntry, error) {
	for ctx.Err() == nil {
		c.mu.Lock()
		now := c.now()
		entry, exists := c.entries[domain]
		if exists || len(c.entries) < siteDNSCacheCapacity {
			entry = c.start(domain, entry, fresh, now)
			c.mu.Unlock()
			return entry, nil
		}
		oldest, next := c.evictionCandidate(now)
		if oldest != "" {
			delete(c.entries, oldest)
			entry = c.start(domain, entry, fresh, now)
			c.mu.Unlock()
			return entry, nil
		}
		changed := c.changed
		c.mu.Unlock()

		var timer *time.Timer
		var ready <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(next.Sub(c.now()))
			ready = timer.C
		}
		select {
		case <-changed:
		case <-ready:
		case <-ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
	return siteDNSCacheEntry{}, ctx.Err()
}

func (c *siteDNSCache) start(domain string, entry siteDNSCacheEntry, fresh bool, now time.Time) siteDNSCacheEntry {
	entry.checking = true
	if fresh {
		entry.lastFresh = now
	}
	c.entries[domain] = entry
	return entry
}

func (c *siteDNSCache) evictionCandidate(now time.Time) (string, time.Time) {
	var oldest string
	var oldestTime, next time.Time
	for name, entry := range c.entries {
		if entry.checking {
			continue
		}
		until := entry.lastFresh.Add(siteDNSFreshInterval)
		if until.After(now) {
			if next.IsZero() || until.Before(next) {
				next = until
			}
		} else if oldest == "" || entry.checked.Before(oldestTime) {
			oldest, oldestTime = name, entry.checked
		}
	}
	return oldest, next
}

func (c *siteDNSCache) put(domain string, entry siteDNSCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[domain] = entry
	close(c.changed)
	c.changed = make(chan struct{})
}
