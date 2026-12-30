package overlayctx

import (
	"context"
	"errors"
)

// ErrAppliedInFlight identifies the storage fence to submit and log adapters.
var ErrAppliedInFlight = errors.New("applied_in_flight")

// ErrCompletionRepairBusy reports a repair pass that already owns the worker.
var ErrCompletionRepairBusy = errors.New("overlay completion repair busy")

const IntentTokenSize = 16

// IntentToken identifies one attempt's durable declared transitions.
type IntentToken [IntentTokenSize]byte

type intentTokenKey struct{}
type admissionBEEFLengthKey struct{}

func WithIntentToken(ctx context.Context, token IntentToken) context.Context {
	return context.WithValue(ctx, intentTokenKey{}, token)
}

func IntentTokenFromContext(ctx context.Context) (IntentToken, bool) {
	if ctx == nil {
		return IntentToken{}, false
	}
	token, ok := ctx.Value(intentTokenKey{}).(IntentToken)
	return token, ok
}

// WithAdmissionBEEFLength carries the byte length of each admission payload.
func WithAdmissionBEEFLength(ctx context.Context, length int) context.Context {
	return context.WithValue(ctx, admissionBEEFLengthKey{}, length)
}

func AdmissionBEEFLength(ctx context.Context) (int, bool) {
	length, ok := ctx.Value(admissionBEEFLengthKey{}).(int)
	return length, ok
}

// CompletionClaims brackets a selection through emission. No topics means
// the entire store. A nil source preserves the standalone reader's behavior.
type CompletionClaims interface {
	BeginCompletionClaim(topics ...string) func() bool
}

func BeginCompletionClaim(source CompletionClaims, topics ...string) func() bool {
	if source == nil {
		return func() bool { return true }
	}
	return source.BeginCompletionClaim(topics...)
}

const IndexCompletionPending = "index completion pending"
const IndexCompletionUnreadable = "index completion state could not be read"
