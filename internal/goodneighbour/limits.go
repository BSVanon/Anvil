// Package goodneighbour provides bounded outbound accounting and limits.
package goodneighbour

import (
	"sync"
	"time"
)

const MaxHosts = 64

const otherHost = "other"

// Limits are the operator-selected outbound ceilings. Zero disables a limit.
type Limits struct {
	AdvertMintsPerDay     int
	SendsPerHostPerMinute int
	RefusalAlertPercent   int
}

// Limiter keeps the small amount of state needed to prevent outbound floods.
// Hosts beyond MaxHosts share the "other" bucket, so untrusted discovery cannot
// make its memory grow.
type Limiter struct {
	mu     sync.Mutex
	limits Limits
	now    func() time.Time
	mints  window
	hosts  map[string]window
}

type window struct {
	start   time.Time
	count   int
	tripped bool
}

// NewLimiter makes a limiter with a bounded host table.
func NewLimiter(limits Limits) *Limiter {
	return newLimiter(limits, time.Now)
}

func newLimiter(limits Limits, now func() time.Time) *Limiter {
	return &Limiter{limits: limits, now: now, hosts: make(map[string]window)}
}

// AllowAdvert records one advert mint. It reports false from the configured
// threshold onward, and opens again at the next UTC day.
func (l *Limiter) AllowAdvert() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mints = advance(l.mints, l.now().UTC(), 24*time.Hour)
	if l.limits.AdvertMintsPerDay > 0 && l.mints.count >= l.limits.AdvertMintsPerDay {
		l.mints.tripped = true
		return false
	}
	l.mints.count++
	return true
}

// AllowSend records an outbound send for host. It reports false from the
// configured threshold onward, and opens again at the next minute window.
func (l *Limiter) AllowSend(host string) bool {
	allowed, _ := l.allowSend(host)
	return allowed
}

// allowSend also reports the first blocked send in the current window. The
// transport uses that edge to log once without logging every later refusal.
func (l *Limiter) allowSend(host string) (allowed, firstBlocked bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	host = l.hostKey(host)
	w := advance(l.hosts[host], l.now().UTC(), time.Minute)
	if l.limits.SendsPerHostPerMinute > 0 && w.count >= l.limits.SendsPerHostPerMinute {
		firstBlocked = !w.tripped
		w.tripped = true
		l.hosts[host] = w
		return false, firstBlocked
	}
	w.count++
	l.hosts[host] = w
	return true, false
}

func (l *Limiter) hostKey(host string) string {
	if _, ok := l.hosts[host]; ok || len(l.hosts) < MaxHosts-1 {
		return host
	}
	return otherHost
}

func advance(w window, now time.Time, span time.Duration) window {
	start := now.Truncate(span)
	if !w.start.Equal(start) {
		return window{start: start}
	}
	return w
}

// Tripped reports whether any current limit is stopping outbound work.
func (l *Limiter) Tripped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mints = advance(l.mints, l.now().UTC(), 24*time.Hour)
	if l.mints.tripped {
		return true
	}
	for host, w := range l.hosts {
		w = advance(w, l.now().UTC(), time.Minute)
		l.hosts[host] = w
		if w.tripped {
			return true
		}
	}
	return false
}

// HostCount is exposed for diagnostics and tests; it never exceeds MaxHosts.
func (l *Limiter) HostCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.hosts)
}
