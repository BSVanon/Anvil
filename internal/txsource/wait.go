package txsource

import (
	"context"
	"time"
)

// PacedProvider identifies one provider skipped by a no-wait pass and the
// earliest time its gate said it might accept another request.
type PacedProvider struct {
	Index int
	Until time.Time
}

// WaitForPacedProviders waits only until the earliest queued wake-up, then
// asks probe to re-probe every queued provider without waiting, in the order
// supplied. A fresh pacing refusal keeps that provider queued at its new
// wake-up; every other miss removes it. This repeats until probe succeeds,
// every provider leaves the queue, or ctx ends. Callers decide which gate
// refusals are eligible to wait for, so daily caps and raw-fetch cool-downs
// can remain skips while spent-status cool-downs remain delays.
func WaitForPacedProviders(ctx context.Context, queued []PacedProvider, probe func(index int) (done bool, next *GateRefusal, err error)) (bool, error) {
	for len(queued) > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		earliest := queued[0].Until
		for _, item := range queued[1:] {
			if item.Until.Before(earliest) {
				earliest = item.Until
			}
		}
		delay := time.Until(earliest)
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, ctx.Err()
			case <-timer.C:
			}
		}

		nextQueue := make([]PacedProvider, 0, len(queued))
		for _, item := range queued {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			done, refusal, err := probe(item.Index)
			if err != nil {
				return false, err
			}
			if done {
				return true, nil
			}
			if refusal != nil {
				nextQueue = append(nextQueue, PacedProvider{Index: item.Index, Until: refusal.Until})
			}
		}
		queued = nextQueue
	}
	return false, nil
}
