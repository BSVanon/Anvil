package wallet

import (
	"log/slog"
	"sync/atomic"

	"github.com/BSVanon/Anvil/internal/netguard"
)

// scanPruneFailures counts the prunes that failed inside ScanCandidates; a
// failure is logged with the error's class and this count only, never a
// script, address or key.
type scanPruneFailures struct {
	logger atomic.Pointer[slog.Logger]
	count  atomic.Int64
}

// SetLogger sets where a failed prune inside ScanCandidates is reported.
func (s *PaymentScriptStore) SetLogger(logger *slog.Logger) {
	if s != nil && logger != nil {
		s.pruneFailures.logger.Store(logger)
	}
}

// warnPruneFailed records one failed prune: the error class and the number of
// failures so far.
func (s *PaymentScriptStore) warnPruneFailed(err error) {
	logger := s.pruneFailures.logger.Load()
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("the payment script prune failed; the next scanner pass retries",
		"error_class", netguard.ErrorClass(err), "failures", s.pruneFailures.count.Add(1))
}
