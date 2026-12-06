package channels

import (
	"context"
	"errors"
	"time"
)

// maxFetchesInFlight bounds the proof fetches a node leaves running after a
// deadline cut them off: the fetcher takes no context, so a slow provider's
// call finishes in its own goroutine and releases its slot when it does.
const maxFetchesInFlight = 8

var errLookupDeadline = errors.New("proof lookup passed its deadline")

// fetchBEEFBounded is s.proofs.FetchBEEF with the scheduler's lookup deadline
// (K2, CH2-R2-3): one slow provider cannot hold a pass, and so cannot hold a
// later due close, for longer than the deadline.
func (s *Service) fetchBEEFBounded(ctx context.Context, txid string) ([]byte, string, error) {
	select {
	case s.fetchSlots <- struct{}{}:
	default:
		return nil, "", errors.New("proof lookups are already in flight")
	}
	type answer struct {
		beef   []byte
		source string
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		defer func() { <-s.fetchSlots }()
		var got answer
		got.beef, got.source, got.err = s.proofs.FetchBEEF(txid)
		done <- got
	}()
	timer := time.NewTimer(s.lookupDeadline)
	defer timer.Stop()
	select {
	case got := <-done:
		return got.beef, got.source, got.err
	case <-timer.C:
		return nil, "", errLookupDeadline
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
}
