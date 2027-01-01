package handles

import (
	"context"
	"sync"
	"time"
)

const (
	maxResolveWaiters = 1024
	maxResolveFlights = 64
	maxFlightJoins    = 256
	maxChildCalls     = 256
	maxFocusReads     = 4

	// The watcher's limit in spendwatch/check_detailed.go plus a one-second margin.
	childCallTimeout = 8*time.Second + time.Second
)

// resolveWork is shared by the node's resolver calls.
type resolveWork struct {
	waiters   chan struct{}
	decisions flightGroup[Request, Result]
	children  childSlots
	focus     chan struct{}
}

func newResolveWork() *resolveWork {
	return &resolveWork{
		waiters:  make(chan struct{}, maxResolveWaiters),
		children: make(childSlots, maxChildCalls),
		focus:    make(chan struct{}, maxFocusReads),
	}
}

// acquireWaiter is called once before admission. The caller defers release
// until Resolve returns, including any gate and rerun after a flight completes.
func (w *resolveWork) acquireWaiter() (release func(), reason Reason) {
	if !tryTake(w.waiters) {
		return nil, ReasonBusy
	}
	return func() { <-w.waiters }, ""
}

// joinDecision uses the validated, effective age as part of the key. The
// callback owns the decision's deadline and runs only for a newly created flight.
func (w *resolveWork) joinDecision(req Request, age time.Duration, decide func() Result) (*flight[Result], Reason) {
	req.MaxRevocationAge = age
	f := w.decisions.start(req, maxResolveFlights, maxFlightJoins, decide)
	if f == nil {
		return nil, ReasonBusy
	}
	return f, ""
}

func (w *resolveWork) acquireFocus(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case w.focus <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (w *resolveWork) releaseFocus() { <-w.focus }

func tryTake(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// childSlots is also passed directly as spendwatch.Config.WalkSlots. Watcher
// calls must never go through runChild because the watcher's walk takes its own
// slot from this channel.
type childSlots chan struct{}

// runChild returns false for an unknown fact. The child keeps its slot until
// its goroutine exits, even when its caller or the detached context has expired.
func runChild[T any](ctx context.Context, slots childSlots, call func(context.Context) T) (T, bool) {
	if ctx.Err() != nil || !tryTake(slots) {
		var zero T
		return zero, false
	}
	childCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), childCallTimeout)
	f := &flight[T]{done: make(chan struct{})}
	go func() {
		defer func() {
			_ = recover()
			cancel()
			<-slots
			close(f.done)
		}()
		f.value = call(childCtx)
		f.returned = true
	}()
	return f.wait(ctx)
}

type flight[T any] struct {
	done     chan struct{}
	value    T
	returned bool
	joins    int // cumulative admissions, including the first, under the group lock
}

func (f *flight[T]) wait(ctx context.Context) (T, bool) {
	select {
	case <-f.done:
		if f.returned && ctx.Err() == nil {
			return f.value, true
		}
	case <-ctx.Done():
	}
	var zero T
	return zero, false
}

type flightGroup[K comparable, T any] struct {
	mu      sync.Mutex
	entries map[K]*flight[T]
}

// start joins an existing flight or starts the callback for a new one. Zero
// disables a limit. A refused admission leaves the table untouched.
func (g *flightGroup[K, T]) start(key K, maxFlights, maxJoins int, run func() T) *flight[T] {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := g.entries[key]; f != nil {
		if maxJoins > 0 && f.joins >= maxJoins {
			return nil
		}
		f.joins++
		return f
	}
	if maxFlights > 0 && len(g.entries) >= maxFlights {
		return nil
	}
	if g.entries == nil {
		g.entries = make(map[K]*flight[T])
	}
	f := &flight[T]{done: make(chan struct{}), joins: 1}
	g.entries[key] = f
	go func() {
		defer func() {
			_ = recover()
			g.mu.Lock()
			delete(g.entries, key)
			close(f.done)
			g.mu.Unlock()
		}()
		f.value = run()
		f.returned = true
	}()
	return f
}

type outpointKey struct {
	outpoint string
	fresh    bool
}

// outpointFlights shares a watcher call until it returns. Each resolver uses
// one group, keyed by canonical outpoint and the regular or fresh check mode.
type outpointFlights[T any] struct {
	calls flightGroup[outpointKey, T]
}

func (g *outpointFlights[T]) start(outpoint string, fresh bool, call func() T) *flight[T] {
	return g.calls.start(outpointKey{outpoint: outpoint, fresh: fresh}, 0, 0, call)
}
