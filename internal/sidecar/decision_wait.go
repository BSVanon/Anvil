package sidecar

import "context"

type decisionWaitKey struct{}

// WithDecisionWait lets a guarded route exchange its shared work permits
// during the bounded side-car call.
func WithDecisionWait(ctx context.Context, wait func(context.Context, func() bool) (bool, error)) context.Context {
	return context.WithValue(ctx, decisionWaitKey{}, wait)
}

func waitForDecision(ctx context.Context, decide func() bool) (bool, error) {
	if wait, ok := ctx.Value(decisionWaitKey{}).(func(context.Context, func() bool) (bool, error)); ok {
		return wait(ctx, decide)
	}
	return decide(), nil
}
