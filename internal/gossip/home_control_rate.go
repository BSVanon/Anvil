package gossip

import (
	"context"
	"strings"
	"time"
)

const (
	homeControlWorkPerSecond   = 200.0
	homeControlWorkBurst       = 2000.0
	homeControlBytePerSecond   = 1 << 20
	homeControlByteBurst       = 4 << 20
	homeControlRateCacheLimit  = 1024
	homeControlRateIdleExpiry  = 10 * time.Minute
	homeControlDisconnectGrace = time.Minute
)

type homeControlRate struct {
	tokens         float64
	byteTokens     float64
	lastSeen       time.Time
	disconnectedAt time.Time
}

type homeControlBucket struct {
	tokens   float64
	lastSeen time.Time
}

type homeControlPacer struct {
	started time.Time
	work    float64
	ctx     context.Context
}

func newHomeControlPacer(contexts ...context.Context) *homeControlPacer {
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	return &homeControlPacer{started: time.Now(), ctx: ctx}
}

func (p *homeControlPacer) wait(work int) bool {
	if work < 1 {
		work = 1
	}
	p.work += float64(work)
	available := homeControlWorkBurst + time.Since(p.started).Seconds()*homeControlWorkPerSecond
	if p.work <= available {
		return p.ctx.Err() == nil
	}
	timer := time.NewTimer(time.Duration((p.work - available) / homeControlWorkPerSecond * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-p.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// allowHomeControl applies a dedicated work budget to private-home control
// traffic. It is separate from ordinary envelope/forward capacity because a
// control item can require signature verification or persistent writes.
func (m *Manager) allowHomeControl(peer string, work int) bool {
	if work < 1 {
		work = 1
	}
	cost := float64(work)
	if cost > homeControlWorkBurst {
		return false
	}
	now := m.homeControlNow()
	m.homeRateMu.Lock()
	defer m.homeRateMu.Unlock()
	m.pruneHomeRatesLocked(now)
	rate := m.homeRateLocked(strings.ToLower(peer), now)
	refillHomeBucket(&m.homeNodeRate, now, homeControlWorkPerSecond, homeControlWorkBurst)
	rate.tokens = refillHomeTokens(rate.tokens, rate.lastSeen, now, homeControlWorkPerSecond, homeControlWorkBurst)
	rate.lastSeen = now
	rate.disconnectedAt = time.Time{}
	if rate.tokens < cost || m.homeNodeRate.tokens < cost {
		return false
	}
	rate.tokens -= cost
	m.homeNodeRate.tokens -= cost
	return true
}

func (m *Manager) allowHomeCopyBytes(peer string, bytes int) bool {
	if bytes < 1 {
		bytes = 1
	}
	cost := float64(bytes)
	if cost > homeControlByteBurst {
		return false
	}
	now := m.homeControlNow()
	m.homeRateMu.Lock()
	defer m.homeRateMu.Unlock()
	m.pruneHomeRatesLocked(now)
	rate := m.homeRateLocked(strings.ToLower(peer), now)
	refillHomeBucket(&m.homeNodeBytes, now, homeControlBytePerSecond, homeControlByteBurst)
	rate.byteTokens = refillHomeTokens(rate.byteTokens, rate.lastSeen, now, homeControlBytePerSecond, homeControlByteBurst)
	rate.lastSeen = now
	rate.disconnectedAt = time.Time{}
	if rate.byteTokens < cost || m.homeNodeBytes.tokens < cost {
		return false
	}
	rate.byteTokens -= cost
	m.homeNodeBytes.tokens -= cost
	return true
}

func (m *Manager) homeControlNow() time.Time {
	if m.homeRateNow != nil {
		return m.homeRateNow()
	}
	return time.Now()
}

func (m *Manager) homeRateLocked(peer string, now time.Time) *homeControlRate {
	if rate := m.homeRates[peer]; rate != nil {
		return rate
	}
	for len(m.homeRates) >= homeControlRateCacheLimit {
		oldestKey := ""
		var oldest time.Time
		for key, rate := range m.homeRates {
			if oldestKey == "" || rate.lastSeen.Before(oldest) {
				oldestKey, oldest = key, rate.lastSeen
			}
		}
		delete(m.homeRates, oldestKey)
	}
	rate := &homeControlRate{
		tokens: homeControlWorkBurst, byteTokens: homeControlByteBurst, lastSeen: now,
	}
	m.homeRates[peer] = rate
	return rate
}

func (m *Manager) pruneHomeRatesLocked(now time.Time) {
	for peer, rate := range m.homeRates {
		idle := now.Sub(rate.lastSeen)
		if idle >= homeControlRateIdleExpiry || !rate.disconnectedAt.IsZero() && now.Sub(rate.disconnectedAt) >= homeControlDisconnectGrace {
			delete(m.homeRates, peer)
		}
	}
}

func (m *Manager) markHomeControlDisconnected(peer string) {
	if peer == "" {
		return
	}
	m.homeRateMu.Lock()
	if rate := m.homeRates[strings.ToLower(peer)]; rate != nil {
		rate.disconnectedAt = m.homeControlNow()
	}
	m.homeRateMu.Unlock()
}

func refillHomeBucket(bucket *homeControlBucket, now time.Time, perSecond, burst float64) {
	if bucket.lastSeen.IsZero() {
		bucket.tokens, bucket.lastSeen = burst, now
		return
	}
	bucket.tokens = refillHomeTokens(bucket.tokens, bucket.lastSeen, now, perSecond, burst)
	bucket.lastSeen = now
}

func refillHomeTokens(tokens float64, lastSeen, now time.Time, perSecond, burst float64) float64 {
	tokens += now.Sub(lastSeen).Seconds() * perSecond
	if tokens > burst {
		return burst
	}
	return tokens
}
