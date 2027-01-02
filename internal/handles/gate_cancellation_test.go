package handles

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReturnGateB3CancellationDuringClaims(t *testing.T) {
	for i, name := range []string{"ok1", "ok2"} {
		t.Run(name, func(t *testing.T) {
			f := newGateFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.onClaim = func(n int) {
				if n == i+1 {
					cancel()
				}
			}
			require.Equal(t, unavailable(ReasonTimeout), f.run(ctx, f.draft(), f.fresh))
			require.Equal(t, i+1, f.claims)
			require.Zero(t, f.reruns)
		})
	}
}

func TestReturnGateB3CancellationDuringReadFault(t *testing.T) {
	for _, step := range []string{"tip", "snapshot", "candidates", "advert", "identitySeq", "messageBoxSeq", "tip2"} {
		t.Run(step, func(t *testing.T) {
			f := newGateFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.readFault, f.onFault = step, cancel
			if step == "tip2" {
				f.onClaim = func(n int) {
					if n == 2 {
						f.readFault = "tip"
					}
				}
			}
			require.Equal(t, unavailable(ReasonTimeout), f.run(ctx, f.draft(), f.fresh))
			require.Zero(t, f.reruns)
		})
	}
}

func TestReturnGateB3CancellationDuringRelease(t *testing.T) {
	for _, step := range []string{"candidates", "advert", "identitySeq", "messageBoxSeq"} {
		t.Run(step, func(t *testing.T) {
			f := newGateFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.readFault = step
			f.onFault = func() {
				require.NoError(t, ctx.Err())
				f.readFault, f.onFault = "release", cancel
			}
			require.Equal(t, unavailable(ReasonStoreError), f.run(ctx, f.draft(), f.fresh))
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Equal(t, 1, f.claims)
			require.Zero(t, f.reruns)
		})
	}
}

func TestReturnGateB3CancellationAtClock(t *testing.T) {
	for _, tc := range []struct {
		name string
		held int
	}{
		{"room_for_rerun", 0},
		{"at_capacity", maxResolveFlights},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			releaseHeld := make(chan struct{})
			defer close(releaseHeld)
			f.gate.now = func() time.Time {
				for i := range tc.held {
					flight, reason := f.work.joinDecision(Request{}, time.Duration(i+2)*time.Second, func() Result {
						<-releaseHeld
						return Result{}
					})
					require.Empty(t, reason)
					t.Cleanup(func() { _, _ = flight.Wait(context.Background()) })
				}
				cancel()
				return f.now.Add(2 * time.Second)
			}
			// Keep an incorrectly admitted rerun visible until it can be counted.
			releaseFresh := make(chan struct{})
			got := f.run(ctx, f.draft(), func() Result {
				f.reruns++
				<-releaseFresh
				return Result{}
			})
			pending := f.work.decisions.Len()
			done, _ := f.work.decisions.Pending(decisionFlightKey{request: Request{MaxRevocationAge: time.Second}, fresh: true})
			close(releaseFresh)
			if done != nil {
				<-done
			}
			require.Equal(t, unavailable(ReasonTimeout), got)
			require.Zero(t, f.reruns)
			require.Equal(t, tc.held, pending)
		})
	}
}
