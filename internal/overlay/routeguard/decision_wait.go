package routeguard

import (
	"context"

	"github.com/BSVanon/Anvil/internal/sidecar"
)

// AdmissionContext hands off large-body, execution and CPU permits during side-car waits.
// The ticket keeps its memory reservation through the submit.
func (s *Submit) AdmissionContext(ctx context.Context) context.Context {
	t := s.t
	return sidecar.WithDecisionWait(ctx, func(ctx context.Context, decide func() bool) (bool, error) {
		t.mu.Lock()
		hadBig, hadExec := t.held[slotBig], t.held[slotExec]
		t.mu.Unlock()
		t.LeaveCPU()
		t.handOnExec()
		t.leave(slotBig)
		if !decide() {
			return false, nil
		}
		if hadBig {
			if err := t.take(ctx, slotBig); err != nil {
				return false, err
			}
		}
		if hadExec {
			if err := t.take(ctx, slotExec); err != nil {
				return false, err
			}
		}
		if err := t.EnterCPU(ctx); err != nil {
			t.leave(slotExec) // No work ran since acquiring it.
			return false, err
		}
		return true, ctx.Err()
	})
}

// LookupContext exchanges the JSON permit for one from the decision pool.
// The shared JSON permit is needed again for hydration and serialization.
func (t *Ticket) LookupContext(ctx context.Context) context.Context {
	return sidecar.WithDecisionWait(ctx, func(ctx context.Context, decide func() bool) (bool, error) {
		pool := t.g.lookupDecision
		if !pool.TryAcquire(1) {
			return false, ErrBusy
		}
		t.leave(slotJSON)
		decided := func() bool {
			defer pool.Release(1)
			return decide()
		}()
		if !decided {
			return false, nil
		}
		if err := t.take(ctx, slotJSON); err != nil {
			return false, err
		}
		return true, ctx.Err()
	})
}
