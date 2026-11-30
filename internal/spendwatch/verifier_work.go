package spendwatch

import (
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxAbandonedSpendVerificationWork = 16
	abandonedWorkWarningInterval      = time.Minute
)

var errSpendVerificationWorkLimit = errors.New("spend verification work capacity is exhausted")

var spendVerificationWork = newVerificationWorkGuard(maxAbandonedSpendVerificationWork)

type verificationWorkGuard struct {
	tokens chan struct{}

	mu        sync.Mutex
	abandoned int
	drained   chan struct{}
	lastWarn  time.Time
	refusals  atomic.Uint64
}

type guardedVerificationWork struct {
	guard *verificationWorkGuard
	state atomic.Uint32 // 0: watched, 1: abandoned, 2: complete
}

func newVerificationWorkGuard(limit int) *verificationWorkGuard {
	drained := make(chan struct{})
	close(drained)
	return &verificationWorkGuard{tokens: make(chan struct{}, limit), drained: drained}
}

func (g *verificationWorkGuard) abandonedAtLimit() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.abandoned >= cap(g.tokens)
}

func (g *verificationWorkGuard) tryStart() (*guardedVerificationWork, bool) {
	select {
	case g.tokens <- struct{}{}:
		return &guardedVerificationWork{guard: g}, true
	default:
		g.noteRefusal()
		return nil, false
	}
}

func (g *verificationWorkGuard) noteRefusal() {
	total := g.refusals.Add(1)
	now := time.Now()
	g.mu.Lock()
	if now.Sub(g.lastWarn) < abandonedWorkWarningInterval {
		g.mu.Unlock()
		return
	}
	g.lastWarn = now
	abandoned := g.abandoned
	g.mu.Unlock()
	slog.Default().Warn("spend verification work capacity reached; treating the claim as not verified",
		"abandoned_work", abandoned, "limit", cap(g.tokens), "refused_total", total)
}

func (g *verificationWorkGuard) abandonedCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.abandoned
}

func (g *verificationWorkGuard) refusalCount() uint64 { return g.refusals.Load() }

func (g *verificationWorkGuard) drainedChannel() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.drained
}

func (w *guardedVerificationWork) abandon() bool {
	if !w.state.CompareAndSwap(0, 1) {
		return false
	}
	g := w.guard
	g.mu.Lock()
	if g.abandoned == 0 {
		g.drained = make(chan struct{})
	}
	g.abandoned++
	g.mu.Unlock()
	return true
}

func (w *guardedVerificationWork) complete() {
	g := w.guard
	previous := w.state.Swap(2)
	<-g.tokens
	if previous == 1 {
		g.mu.Lock()
		g.abandoned--
		if g.abandoned == 0 {
			close(g.drained)
		}
		g.mu.Unlock()
	}
}
