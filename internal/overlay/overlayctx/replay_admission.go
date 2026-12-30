package overlayctx

import "context"

type replayAdmissionKey struct{}

// WithReplayAdmissionCheck supplies the primary-state check for an index
// writer that serializes admissions and removals.
func WithReplayAdmissionCheck(ctx context.Context, check func() (bool, error)) context.Context {
	return context.WithValue(ctx, replayAdmissionKey{}, check)
}

func CheckReplayAdmission(ctx context.Context) (bool, error) {
	if check, ok := ctx.Value(replayAdmissionKey{}).(func() (bool, error)); ok {
		return check()
	}
	return true, nil
}
