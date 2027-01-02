package spendwatch

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestF4SlottedSharedCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		check        func(*Watcher, context.Context, string) (DetailedResult, error)
	}{
		{"detailed", "", (*Watcher).CheckDetailed},
		{"fresh", "fresh:", (*Watcher).CheckDetailedFresh},
		{"quiet", "quiet:", (*Watcher).CheckDetailed},
		{"fresh quiet", "fresh:quiet:", (*Watcher).CheckDetailedFresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slots := make(chan struct{}, 1)
				w, calls, release := f4BlockedWalk(slots, true)
				defer release()
				ctx := t.Context()
				if strings.Contains(tc.prefix, "quiet:") {
					ctx = logquiet.With(ctx)
				}
				outpoint := strings.Repeat("a", 64) + "_0"
				key := tc.prefix + outpoint
				check := func(ctx context.Context, outpoint string) (DetailedResult, error) {
					return tc.check(w, ctx, outpoint)
				}
				var done <-chan struct{}
				assertFlight := func(wantJoins int) {
					current, joins := w.slotted.Pending(key)
					require.NotNil(t, current, "blocked walk has no shared completion")
					if done == nil {
						done = current
					}
					require.Equal(t, done, current)
					require.Equal(t, wantJoins, joins)
					require.Equal(t, 1, w.slotted.Len())
					require.Len(t, slots, 1)
					require.EqualValues(t, 1, calls.Load())
				}
				const deadline = 25 * time.Millisecond
				for i := 1; i <= 12; i++ {
					start := time.Now()
					caller, cancel := context.WithTimeout(ctx, deadline)
					wantF4Unknown(t, startF4Check(caller, check, outpoint), ReasonTimeout)
					cancel()
					require.Equal(t, deadline, time.Since(start))
					assertFlight(i)
				}
				for wave := 1; wave <= 2; wave++ {
					caller, cancel := context.WithTimeout(ctx, deadline)
					var results [1024]<-chan f4CheckResult
					for i := range results {
						results[i] = startF4Check(caller, check, outpoint)
					}
					synctest.Wait()
					assertFlight(12 + wave*len(results))
					for _, result := range results {
						wantF4Unknown(t, result, ReasonTimeout)
					}
					cancel()
					assertFlight(12 + wave*len(results))
				}
				wantF4Unknown(t, startF4Check(ctx, check, strings.Repeat("b", 64)+"_0"), ReasonBusy)
				release()
				<-done
				require.Zero(t, w.slotted.Len())
				require.Empty(t, slots)
				for i := int64(2); i <= 4; i++ {
					wantF4Unknown(t, startF4Check(ctx, check, outpoint), ReasonSourceNotFound)
					require.Equal(t, i, calls.Load())
				}
			})
		})
	}
}

func TestF4SlottedFallbackDeadline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chain bool
		want  time.Duration
	}{
		{"slots only", false, 8 * time.Second},
		{"with chain", true, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slots := make(chan struct{}, 1)
				w, calls, release := f4BlockedWalk(slots, tc.chain)
				defer release()
				start := time.Now()
				result := startF4Check(context.Background(), w.CheckDetailed, strings.Repeat("a", 64)+"_0")
				select {
				case got := <-result:
					require.NoError(t, got.err)
					require.Equal(t, StatusUnknown, got.answer.Status)
					require.Equal(t, ReasonTimeout, got.answer.Reason)
					require.Equal(t, tc.want, time.Since(start))
				case <-time.After(tc.want + time.Second):
					t.Fatal("caller without a deadline did not time out")
				}
				require.Len(t, slots, 1)
				require.EqualValues(t, 1, calls.Load())
			})
		})
	}
}

func f4BlockedWalk(slots chan struct{}, chain bool) (*Watcher, *atomic.Int64, func()) {
	release := make(chan struct{})
	calls := new(atomic.Int64)
	block := func() {
		if calls.Add(1) == 1 {
			<-release
		}
	}
	cfg := Config{
		WalkSlots: slots,
		Source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
			if !chain {
				block()
			}
			return nil, "", nil
		},
	}
	if chain {
		cfg.Chain = func() (headers.TipRef, error) {
			block()
			return headers.TipRef{}, nil
		}
	}
	return New(cfg), calls, sync.OnceFunc(func() { close(release) })
}
