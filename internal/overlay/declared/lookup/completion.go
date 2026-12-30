package lookup

import "errors"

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

// IsCompletionServiceFailed reports a namespace waiting for an operator fix.
func IsCompletionServiceFailed(err error) bool { return errors.Is(err, errClearIncomplete) }
