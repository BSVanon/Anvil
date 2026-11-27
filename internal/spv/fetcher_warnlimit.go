package spv

import (
	"sync"
	"time"
)

// folderWarnInterval and folderWarnMaxKeys bound ProofFetcher's
// folder-mismatch warning: each txid is logged at most once per interval,
// and at most folderWarnMaxKeys txids are remembered at a time.
const (
	folderWarnInterval = time.Minute
	folderWarnMaxKeys  = 1024
)

// warnLimiter allows one warning per key per interval, so a request
// repeated for the same txid cannot flood the log with the same line.
// Built here rather than shared with internal/txsource or internal/content,
// whose limiters are their own packages' state. A nil *warnLimiter allows
// everything.
type warnLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	maxKeys  int
	last     map[string]time.Time
	now      func() time.Time
}

func newWarnLimiter(interval time.Duration, maxKeys int) *warnLimiter {
	return &warnLimiter{interval: interval, maxKeys: maxKeys, last: make(map[string]time.Time), now: time.Now}
}

// allow reports whether a warning for key may be logged now, and if so
// records it. When maxKeys keys were all logged within the last interval,
// a new key is refused until one of them ages out, which keeps the map,
// and the log, bounded.
func (l *warnLimiter) allow(key string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if t, ok := l.last[key]; ok && now.Sub(t) < l.interval {
		return false
	}
	if _, ok := l.last[key]; !ok && len(l.last) >= l.maxKeys {
		for k, t := range l.last {
			if now.Sub(t) >= l.interval {
				delete(l.last, k)
			}
		}
		if len(l.last) >= l.maxKeys {
			return false
		}
	}
	l.last[key] = now
	return true
}
