package flightgroup

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAdmissionFreedAfterCancel(t *testing.T) {
	checkCanceledAdmission(t, true)
}

func TestAdmissionCapacityAfterCancel(t *testing.T) {
	checkCanceledAdmission(t, false)
}

func checkCanceledAdmission(t *testing.T, freed bool) {
	t.Helper()
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	var group Group[string, int]
	group.entries = make(map[string]*Flight[int])
	if freed {
		group.entries["other"] = &Flight[int]{}
	}
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queued, done := make(chan struct{}), make(chan struct{})
	var flight *Flight[int]
	var joined bool
	var err error
	group.mu.Lock()
	go func() {
		close(queued)
		flight, joined, err = group.StartContext(ctx, "waiter", 1, 1, func() int {
			calls.Add(1)
			return 1
		})
		close(done)
	}()
	<-queued
	// Give the waiter a turn to reach the held admission mutex.
	runtime.Gosched()
	cancel()
	if freed {
		delete(group.entries, "other")
	} else {
		group.entries["other"] = &Flight[int]{}
	}
	group.mu.Unlock()
	<-done
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, flight)
	require.False(t, joined)
	require.Zero(t, calls.Load())
	pending, joins := group.Pending("waiter")
	require.Nil(t, pending)
	require.Zero(t, joins)
}
