package envelope

import (
	"errors"
	"time"
)

// DefaultMaxFutureSkew is how far ahead of the receive time an envelope's
// signed timestamp may be (envelopes.max_future_skew_secs).
const DefaultMaxFutureSkew = 600 * time.Second

// ErrFutureTimestamp is returned by IngestFrom for an envelope dated beyond
// the receive time plus the allowed skew. Callers answer with a fixed body.
var ErrFutureTimestamp = errors.New("envelope timestamp is too far in the future")

// SetMaxFutureSkew sets the skew in seconds; a value of zero or less keeps the
// current one. Call before the store takes traffic.
func (s *Store) SetMaxFutureSkew(secs int) {
	if secs > 0 {
		s.maxFutureSkew.Store(int64(secs))
	}
}

func (s *Store) futureSkewSecs() int64 {
	if v := s.maxFutureSkew.Load(); v > 0 {
		return v
	}
	return int64(DefaultMaxFutureSkew / time.Second)
}

// tooFarAhead reports a timestamp past now plus the skew. Timestamp 0 is a
// legacy envelope that IngestFrom backfills, so it is never ahead.
func (s *Store) tooFarAhead(timestamp int64, now time.Time) bool {
	return timestamp != 0 && timestamp > now.Unix()+s.futureSkewSecs()
}

// admitTimestamp sets the receive time, refuses a timestamp past the skew, and
// backfills a missing one. Legacy envelopes signed with timestamp 0 verify
// (the digest is computed with 0) and then take the receive time for
// storage and query; zeroTimestamp remembers that, so a replayed one can
// never update a rule pin.
func (s *Store) admitTimestamp(env *Envelope) error {
	env.ReceivedAt = time.Now()
	if s.tooFarAhead(env.Timestamp, env.ReceivedAt) {
		return ErrFutureTimestamp
	}
	env.zeroTimestamp = env.Timestamp == 0
	if env.zeroTimestamp {
		env.Timestamp = env.ReceivedAt.Unix()
	}
	return nil
}

// FutureDated reports whether a signed timestamp lies past now plus the skew,
// so a caller can drop such an envelope before it marks it seen.
func (s *Store) FutureDated(timestamp int64) bool {
	return s.tooFarAhead(timestamp, time.Now())
}
