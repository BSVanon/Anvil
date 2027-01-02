package handles

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/flightgroup"
	"github.com/stretchr/testify/require"
)

func TestResolveFlightCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		work := newResolveWork()
		stop := make(chan struct{})
		release := sync.OnceFunc(func() { close(stop) })
		defer release()
		run := func() Result { <-stop; return Result{Outcome: OutcomeFound} }
		for i := range 64 {
			f, reason := work.joinDecision(Request{}, time.Second+time.Duration(i), run)
			require.NotNil(t, f)
			require.Empty(t, reason)
		}
		unexpected := make(chan struct{}, 1)
		f, reason := work.joinDecision(Request{}, 2*time.Second, func() Result {
			unexpected <- struct{}{}
			return Result{}
		})
		synctest.Wait()
		require.Nil(t, f)
		require.Equal(t, ReasonBusy, reason)
		require.Equal(t, 64, work.decisions.Len())
		require.Empty(t, unexpected)
		release()
		synctest.Wait()
		require.Zero(t, work.decisions.Len())
	})
}

func TestResolveFlightJoinLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		work := newResolveWork()
		stop := make(chan struct{})
		defer close(stop)
		first, reason := work.joinDecision(Request{}, time.Second, func() Result {
			<-stop
			return Result{Outcome: OutcomeFound}
		})
		require.Empty(t, reason)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		unexpected := make(chan struct{}, 256)
		run := func() Result { unexpected <- struct{}{}; return Result{} }
		for range 255 {
			f, reason := work.joinDecision(Request{MaxRevocationAge: time.Second}, time.Second, run)
			require.Empty(t, reason)
			require.Same(t, first, f)
			_, ok := f.Wait(ctx)
			require.False(t, ok)
		}
		f, reason := work.joinDecision(Request{}, time.Second, run)
		synctest.Wait()
		require.Nil(t, f)
		require.Equal(t, ReasonBusy, reason)
		require.Empty(t, unexpected)
	})
}

func TestResolveWaiterPermits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		work := newResolveWork()
		waiters := make([]func(), 0, 1024)
		run := func() Result { return Result{Outcome: OutcomeFound} }
		for range 4 {
			stop := make(chan struct{})
			release := sync.OnceFunc(func() { close(stop) })
			defer release()
			for range 256 {
				permit, reason := work.acquireWaiter()
				require.Empty(t, reason)
				waiters = append(waiters, permit)
				_, reason = work.joinDecision(Request{}, time.Second, func() Result { <-stop; return run() })
				require.Empty(t, reason)
			}
			release()
			synctest.Wait()
			require.Zero(t, work.decisions.Len())
		}
		permit, reason := work.acquireWaiter()
		require.Nil(t, permit)
		require.Equal(t, ReasonBusy, reason)

		// A caller already holding a permit can rerun while the pool is full.
		f, reason := work.joinDecision(Request{}, time.Second, run)
		require.Empty(t, reason)
		result, ok := f.Wait(t.Context())
		require.True(t, ok)
		require.Equal(t, OutcomeFound, result.Outcome)
		require.Len(t, work.waiters, 1024)
		for _, release := range waiters {
			release()
		}
		require.Empty(t, work.waiters)
		permit, reason = work.acquireWaiter()
		require.Empty(t, reason)
		permit()
	})
}

func TestResolveChildSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		work := newResolveWork()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		stop := make(chan struct{})
		release := sync.OnceFunc(func() { close(stop) })
		defer release()
		started := make(chan context.Context, 256)
		finished := make(chan bool, 256)
		start := time.Now()
		for range 256 {
			go func() {
				_, ok := runChild(ctx, work.children, func(ctx context.Context) int {
					started <- ctx
					<-stop
					return 1
				})
				finished <- ok
			}()
		}
		synctest.Wait()
		require.Len(t, started, 256)
		require.Empty(t, finished)
		childCtx := <-started
		deadline, ok := childCtx.Deadline()
		require.True(t, ok)
		require.Equal(t, start.Add(9*time.Second), deadline)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, finished, 256)
		for range 256 {
			require.False(t, <-finished)
		}
		require.NoError(t, childCtx.Err())
		unexpected := make(chan struct{}, 1)
		value, ok := runChild(t.Context(), work.children, func(context.Context) int {
			unexpected <- struct{}{}
			return 1
		})
		require.False(t, ok)
		require.Zero(t, value)
		synctest.Wait()
		require.Empty(t, unexpected)
		time.Sleep(8 * time.Second)
		synctest.Wait()
		require.ErrorIs(t, childCtx.Err(), context.DeadlineExceeded)
		require.Len(t, work.children, 256)
		release()
		synctest.Wait()
		require.Empty(t, work.children)
		value, ok = runChild(t.Context(), work.children, func(context.Context) int { return 42 })
		require.True(t, ok)
		require.Equal(t, 42, value)
	})
}

func TestResolveOutpointFlights(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var flights outpointFlights[int]
		stop := make(chan struct{})
		release := sync.OnceFunc(func() { close(stop) })
		defer release()
		const outpoint = "output.0"
		regular := flights.start(outpoint, false, func() int { <-stop; return 1 })
		fresh := flights.start(outpoint, true, func() int { <-stop; return 2 })
		other := flights.start("output.1", false, func() int { <-stop; return 3 })
		unexpected := make(chan struct{}, 2)
		run := func() int { unexpected <- struct{}{}; return 0 }
		require.Same(t, regular, flights.start(outpoint, false, run))
		require.Same(t, fresh, flights.start(outpoint, true, run))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, ok := regular.Wait(ctx)
		require.False(t, ok)
		require.Same(t, regular, flights.start(outpoint, false, run))
		release()
		for i, f := range []*flightgroup.Flight[int]{regular, fresh, other} {
			value, ok := f.Wait(t.Context())
			require.True(t, ok)
			require.Equal(t, i+1, value)
		}
		require.Empty(t, unexpected)
		value, ok := flights.start(outpoint, false, func() int { return 4 }).Wait(t.Context())
		require.True(t, ok)
		require.Equal(t, 4, value)
	})
}

func TestResolveFocusSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		work := newResolveWork()
		for range 4 {
			require.True(t, work.acquireFocus(t.Context()))
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.False(t, work.acquireFocus(ctx))
		work.releaseFocus()
		require.True(t, work.acquireFocus(t.Context()))
		for range 4 {
			work.releaseFocus()
		}
		require.Empty(t, work.focus)
	})
}

type resolveWaitResult[T any] struct {
	value T
	ok    bool
}

func testResolveExits(t *testing.T, check func(*testing.T, func())) {
	t.Helper()
	for _, tc := range []struct {
		name string
		exit func()
	}{
		{"Panic", func() { panic("callback failed") }},
		{"Goexit", runtime.Goexit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { check(t, tc.exit) })
		})
	}
}

func TestResolveDecisionFlightExit(t *testing.T) {
	testResolveExits(t, func(t *testing.T, exit func()) {
		work := newResolveWork()
		checkResolveFlightExit(t, exit, Result{Outcome: OutcomeFound}, func(run func() Result) *flightgroup.Flight[Result] {
			f, reason := work.joinDecision(Request{}, time.Second, run)
			require.Empty(t, reason)
			return f
		})
		stop := make(chan struct{})
		defer close(stop)
		for i := range 64 {
			f, reason := work.joinDecision(Request{}, 2*time.Second+time.Duration(i), func() Result {
				<-stop
				return Result{}
			})
			require.Empty(t, reason)
			require.NotNil(t, f)
		}
		require.Equal(t, 64, work.decisions.Len())
	})
}

func TestResolveOutpointFlightExit(t *testing.T) {
	testResolveExits(t, func(t *testing.T, exit func()) {
		var flights outpointFlights[int]
		checkResolveFlightExit(t, exit, 42, func(run func() int) *flightgroup.Flight[int] {
			return flights.start("output.0", false, run)
		})
		require.Zero(t, flights.calls.Len())
	})
}

func TestResolveChildCallExit(t *testing.T) {
	testResolveExits(t, func(t *testing.T, exit func()) {
		work := newResolveWork()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		runWave := func(call func() int, want resolveWaitResult[int]) {
			stop := make(chan struct{})
			release := sync.OnceFunc(func() { close(stop) })
			defer release()
			finished := make(chan resolveWaitResult[int], 256)
			for range 256 {
				go func() {
					value, ok := runChild(ctx, work.children, func(context.Context) int {
						<-stop
						return call()
					})
					finished <- resolveWaitResult[int]{value, ok}
				}()
			}
			synctest.Wait()
			require.Len(t, work.children, 256)
			require.Empty(t, finished)
			release()
			synctest.Wait()
			require.Len(t, finished, 256)
			for range 256 {
				require.Equal(t, want, <-finished)
			}
			require.Empty(t, work.children)
		}
		runWave(func() int { exit(); return 0 }, resolveWaitResult[int]{})
		runWave(func() int { return 42 }, resolveWaitResult[int]{42, true})
	})
}

func checkResolveFlightExit[T any](t *testing.T, exit func(), value T, start func(func() T) *flightgroup.Flight[T]) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop := make(chan struct{})
	release := sync.OnceFunc(func() { close(stop) })
	defer release()
	first := start(func() T { <-stop; exit(); return value })
	require.NotNil(t, first)
	finished := make(chan resolveWaitResult[T], 3)
	for _, f := range []*flightgroup.Flight[T]{first, start(func() T { return value }), start(func() T { return value })} {
		require.Same(t, first, f)
		go func() {
			value, ok := f.Wait(ctx)
			finished <- resolveWaitResult[T]{value, ok}
		}()
	}
	synctest.Wait()
	require.Empty(t, finished)
	release()
	synctest.Wait()
	require.Len(t, finished, 3)
	for range 3 {
		require.Equal(t, resolveWaitResult[T]{}, <-finished)
	}
	retry := start(func() T { return value })
	require.NotSame(t, first, retry)
	got, ok := retry.Wait(ctx)
	require.True(t, ok)
	require.Equal(t, value, got)
}
