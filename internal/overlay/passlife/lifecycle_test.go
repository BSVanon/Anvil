package passlife

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPassLifecycleBackoff(t *testing.T) {
	for _, test := range []struct {
		name    string
		backoff Backoff
		delays  []time.Duration
	}{
		{"defaults", Backoff{}, []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}},
		{"parameters", Backoff{First: time.Second, Cap: 3 * time.Second}, []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				life := new(Lifecycle)
				start := time.Now()
				attempts, fail := 0, true
				go life.Run(ctx, test.backoff, true, func(ctx context.Context, epoch uint64) error {
					attempts++
					if fail {
						return errors.New("read failed")
					}
					return life.Publish(ctx, epoch, func() error { return nil })
				})
				for i, delay := range test.delays {
					synctest.Wait()
					require.Equal(t, i, attempts)
					require.Equal(t, delay, life.Snapshot().RetryAt.Sub(start))
					time.Sleep(delay)
					start = start.Add(delay)
				}
				synctest.Wait()
				fail = false
				time.Sleep(test.delays[len(test.delays)-1])
				synctest.Wait()
				require.True(t, life.Snapshot().Verified)
				fail = true
				life.MarkDirty()
				synctest.Wait()
				require.Equal(t, test.delays[0], time.Until(life.Snapshot().RetryAt))
				cancel()
				synctest.Wait()
				require.True(t, life.Snapshot().RetryAt.IsZero())
			})
		})
	}
}

func TestPassLifecycleEpochAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		life := new(Lifecycle)
		life.MarkDirty()
		started := make(chan uint64)
		release := make(chan struct{})
		done := make(chan struct{})
		published := 0
		go func() {
			defer close(done)
			life.Run(ctx, Backoff{}, true, func(ctx context.Context, epoch uint64) error {
				started <- epoch
				<-release
				return life.Publish(ctx, epoch, func() error {
					published++
					return nil
				})
			})
		}()
		require.EqualValues(t, 1, <-started)
		life.MarkDirty()
		life.MarkDirty()
		release <- struct{}{}
		require.EqualValues(t, 3, <-started)
		require.Zero(t, published)
		require.False(t, life.Snapshot().Verified)
		cancel()
		release <- struct{}{}
		<-done
		require.Zero(t, published)
		require.False(t, life.Snapshot().Running)
	})
}

func TestPassLifecycleKeepsVerifiedBoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		life := new(Lifecycle)
		require.NoError(t, life.Publish(ctx, 0, func() error { return nil }))
		attempts := 0
		go life.Run(ctx, Backoff{}, true, func(ctx context.Context, epoch uint64) error {
			attempts++
			return life.Publish(ctx, epoch, func() error { return nil })
		})
		synctest.Wait()
		require.Zero(t, attempts)
		require.True(t, life.Snapshot().Verified)
		require.True(t, life.Snapshot().RetryAt.IsZero())
		life.MarkDirty()
		synctest.Wait()
		require.Equal(t, 1, attempts)
		require.True(t, life.Snapshot().Verified)
	})
}
