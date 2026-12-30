package lookup

import (
	"context"
	"errors"
)

// CompletionServiceName is the registered name for owed replay.
func (s *LookupService) CompletionServiceName() string { return s.declaration.Service }

// WithCompletionAvailable holds the namespace state stable through a write.
func (s *LookupService) WithCompletionAvailable(write func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed {
		return errClearIncomplete
	}
	return write()
}

// IsBadCompletionEvent identifies the declared service's deterministic refusal.
func IsBadCompletionEvent(err error) bool { return errors.Is(err, errBadEvent) }

// IsDamagedCompletionRecord reports terminal damage to a declared primary.
func IsDamagedCompletionRecord(err error) bool { return errors.Is(err, errDamagedRecord) }

type completionDamageKey struct{}

// WithCompletionDamageTracking preserves a damage receipt until owed replay
// has persisted the disposition, even when the index uses a separate store.
func WithCompletionDamageTracking(ctx context.Context) context.Context {
	return context.WithValue(ctx, completionDamageKey{}, true)
}

func tracksCompletionDamage(ctx context.Context) bool {
	return ctx.Value(completionDamageKey{}) != nil
}

// IsCompletionServiceFailed reports a namespace waiting for an operator fix.
func IsCompletionServiceFailed(err error) bool { return errors.Is(err, errClearIncomplete) }
