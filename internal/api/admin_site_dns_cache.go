package api

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/gateway"
	"github.com/BSVanon/Anvil/internal/netguard"
	"golang.org/x/sync/singleflight"
)

const (
	siteDNSCacheTTL      = 60 * time.Second
	siteDNSFreshInterval = 10 * time.Second
	siteDNSCacheCapacity = 1024
)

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
	refresh singleflight.Group
}

func newSiteDNSCache(lookup SiteDNSLookup) *siteDNSCache {
	if lookup == nil {
		lookup = netguard.SystemResolver{}
	}
	return &siteDNSCache{
		lookup: lookup, interfaceAddrs: net.InterfaceAddrs, now: time.Now,
		entries: make(map[string]siteDNSCacheEntry),
		changed: make(chan struct{}),
	}
}

func (c *siteDNSCache) report(ctx context.Context, domain string, apiIPs gateway.APIIPSet, fresh bool) siteDNSReport {
	entry, hit := c.get(domain, fresh, c.now())
	if hit {
		entry.report.Cached = true
		return entry.report
	}

	// Share a refresh across concurrent requests. Its lookups have their own
	// deadlines, so one disconnected operator cannot cancel it for the others.
	lookedUp := false
	value, err, _ := c.refresh.Do(domain, func() (any, error) {
		entry, hit := c.get(domain, fresh, c.now())
		if hit {
			return entry.report, nil
		}
		entry, err := c.reserve(ctx, domain, fresh)
		if err != nil {
			return nil, err
		}
		entry.report = c.resolve(context.WithoutCancel(ctx), domain, apiIPs)
		entry.checked = c.now()
		entry.checking = false
		entry.report.CheckedAt = entry.checked.UTC().Format(time.RFC3339)
		c.put(domain, entry)
		lookedUp = true
		return entry.report, nil
	})
	if err != nil {
		report := emptySiteDNSReport(domain)
		report.CheckedAt = c.now().UTC().Format(time.RFC3339)
		report.setLookupError(err)
		return report
	}
	report := value.(siteDNSReport)
	report.Cached = !lookedUp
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
