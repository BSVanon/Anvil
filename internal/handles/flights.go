package handles

import (
	"context"
	"time"

	"github.com/BSVanon/Anvil/internal/flightgroup"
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

type decisionFlightKey struct {
	request Request
	fresh   bool
}

// resolveWork is shared by the node's resolver calls.
type resolveWork struct {
	waiters   chan struct{}
	decisions flightgroup.Group[decisionFlightKey, Result]
	children  childSlots
	focus     chan struct{}
	selected  func(Request, bool)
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
func (w *resolveWork) joinDecision(req Request, age time.Duration, decide func() Result) (*flightgroup.Flight[Result], Reason) {
	return w.startDecision(context.Background(), req, age, false, decide)
}

func (w *resolveWork) startDecision(ctx context.Context, req Request, age time.Duration, fresh bool, decide func() Result) (*flightgroup.Flight[Result], Reason) {
	key := decisionFlightKey{req, fresh}
	key.request.MaxRevocationAge = age
	f, joined, err := w.decisions.StartContext(ctx, key, maxResolveFlights, maxFlightJoins, decide)
	if err != nil {
		return nil, ReasonTimeout
	}
	if f == nil {
		return nil, ReasonBusy
	}
	if w.selected != nil {
		w.selected(req, joined)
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
	f := flightgroup.Launch(func() T { return call(childCtx) }, func() {
		cancel()
		<-slots
	})
	return f.Wait(ctx)
}

type outpointKey struct {
	outpoint string
	fresh    bool
}

// outpointFlights shares a watcher call until it returns. Each resolver uses
// one group, keyed by canonical outpoint and the regular or fresh check mode.
type outpointFlights[T any] struct {
	calls flightgroup.Group[outpointKey, T]
}

func (g *outpointFlights[T]) start(outpoint string, fresh bool, call func() T) *flightgroup.Flight[T] {
	return g.calls.Start(outpointKey{outpoint: outpoint, fresh: fresh}, 0, 0, call)
}
