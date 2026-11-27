package headers

import (
	"fmt"
	"testing"

	"github.com/libsv/go-p2p/wire"
)

// What the external tests in this directory (package headers_test) need from
// this package's tests: they serve a store through the API, which this
// package's own tests cannot import.

// SeedRealStoreForTest returns a production store holding the fixture's real
// mainnet headers from its first height to top.
func SeedRealStoreForTest(t *testing.T, top uint32) *Store {
	t.Helper()
	c := loadRealChain(t)
	return openSeededStore(t, productionStore, c.first, c.span(c.first, top))
}

// RealHeadersForTest returns the fixture's real mainnet headers lo to hi.
func RealHeadersForTest(t *testing.T, lo, hi uint32) []*wire.BlockHeader {
	t.Helper()
	return loadRealChain(t).span(lo, hi)
}

// FailHeaderReadsForTest makes reads of the stored header at a height fail
// with the error fail returns for it; a nil error reads it normally.
func FailHeaderReadsForTest(s *Store, fail func(height uint32) error) {
	s.mu.Lock()
	s.failHeaderRead = fail
	s.mu.Unlock()
}

// CaptureLogForTest sends the default slog logger, which the store logs to,
// to a buffer for the rest of the test.
func CaptureLogForTest(t *testing.T) fmt.Stringer {
	t.Helper()
	return captureLog(t)
}
