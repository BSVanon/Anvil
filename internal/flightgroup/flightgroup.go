// Package flightgroup lets callers independently wait for one shared result.
package flightgroup

import (
	"context"
	"sync"
)

// Flight holds one completion signal and result for all callers.
type Flight[T any] struct {
	done     chan struct{}
	value    T
	returned bool
	joins    int // cumulative admissions, including the first, under the group lock
}

// Wait returns a result if the callback completed normally while ctx is live.
func (f *Flight[T]) Wait(ctx context.Context) (T, bool) {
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

func (f *Flight[T]) run(run func() T, finish func()) {
	defer func() {
		_ = recover()
		finish()
	}()
	f.value = run()
	f.returned = true
}

// Launch runs work outside a group and calls cleanup before signaling completion.
func Launch[T any](run func() T, cleanup func()) *Flight[T] {
	f := &Flight[T]{done: make(chan struct{})}
	go f.run(run, func() {
		cleanup()
		close(f.done)
	})
	return f
}

// Group shares running flights by key. Its zero value is ready to use.
type Group[K comparable, T any] struct {
	mu      sync.Mutex
	entries map[K]*Flight[T]
}

// Start joins an existing flight or starts the callback for a new one. Zero
// disables a limit. A refused admission leaves the table untouched.
func (g *Group[K, T]) Start(key K, maxFlights, maxJoins int, run func() T) *Flight[T] {
	f, _, _ := g.StartContext(context.Background(), key, maxFlights, maxJoins, run)
	return f
}

// StartContext checks the waiter's context under the admission lock. It returns
// the context error for cancellation and a nil flight for a capacity refusal.
// The bool reports a join, and the context does not control the callback.
func (g *Group[K, T]) StartContext(ctx context.Context, key K, maxFlights, maxJoins int, run func() T) (*Flight[T], bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if f := g.entries[key]; f != nil {
		if maxJoins > 0 && f.joins >= maxJoins {
			return nil, false, nil
		}
		f.joins++
		return f, true, nil
	}
	if maxFlights > 0 && len(g.entries) >= maxFlights {
		return nil, false, nil
	}
	if g.entries == nil {
		g.entries = make(map[K]*Flight[T])
	}
	f := &Flight[T]{done: make(chan struct{}), joins: 1}
	g.entries[key] = f
	go f.run(run, func() {
		g.mu.Lock()
		delete(g.entries, key)
		close(f.done)
		g.mu.Unlock()
	})
	return f, false, nil
}

// Len reports the number of in-flight keys.
func (g *Group[K, T]) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.entries)
}

// Pending lets tests inspect the shared completion signal and admission count.
func (g *Group[K, T]) Pending(key K) (done <-chan struct{}, joins int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := g.entries[key]; f != nil {
		return f.done, f.joins
	}
	return nil, 0
}
