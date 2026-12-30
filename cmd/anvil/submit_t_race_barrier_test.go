package main

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

type submitTRaceSlot struct {
	entered  chan struct{}
	released chan struct{}
	done     chan struct{}
	release  func()
	result   submitTRaceResult
}

func submitTRaceHeld(t *testing.T, install func(func(context.Context, int) error), paths ...submitTRacePath) []submitTRaceResult {
	t.Helper()
	slots := make([]submitTRaceSlot, len(paths))
	for i := range slots {
		slot := &slots[i]
		slot.entered, slot.released, slot.done = make(chan struct{}), make(chan struct{}), make(chan struct{})
		slot.release = sync.OnceFunc(func() { close(slot.released) })
	}
	install(func(ctx context.Context, i int) error {
		close(slots[i].entered)
		return faultAwait(ctx, slots[i].released)
	})
	started := 0
	defer func() {
		for i := range started {
			slots[i].release()
		}
		for i := range started {
			require.NoError(t, faultAwait(t.Context(), slots[i].done))
		}
	}()
	for i, path := range paths {
		slot := &slots[i]
		started++
		go func() {
			defer close(slot.done)
			slot.result = path()
		}()
		require.NoError(t, faultAwait(t.Context(), slot.entered), "path %d did not reach its barrier", i)
	}
	var results []submitTRaceResult
	for i := range slots {
		slot := &slots[i]
		slot.release()
		require.NoError(t, faultAwait(t.Context(), slot.done), "held path %d did not finish", i)
		results = append(results, slot.result)
	}
	return results
}
