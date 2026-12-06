package channels

import (
	"errors"
	"math"
	"time"
)

// A stalled header sync must neither delay a close nor keep selling (K1).
// The chain's blocks come about every ten minutes, so a tip header older than
// five minutes per block already owed the chain another block; the scheduler
// closes against that conservative estimate, never the bare local tip, and a
// paid update is refused once the tip is older than channels.stale_tip_minutes.

const estimatedBlockInterval = 5 * time.Minute

// TipTimeSource is implemented by a header chain that knows when its tip was
// mined (the header store reads the tip header's timestamp). A chain without
// it is never judged stale and is estimated at its tip.
type TipTimeSource interface {
	TipTime() (time.Time, error)
}

// tipAge reports how long ago the tip header says it was mined; ok is false
// when the chain cannot say. A tip stamped in the future has age zero.
func (s *Service) tipAge() (time.Duration, bool) {
	source, ok := s.chain.(TipTimeSource)
	if !ok {
		return 0, false
	}
	mined, err := source.TipTime()
	if err != nil {
		return 0, false
	}
	age := s.now().Sub(mined)
	if age < 0 {
		age = 0
	}
	return age, true
}

// estimatedHeight is max(tip, tip + floor((now - tipHeaderTime) / 5 min)):
// at least the bare tip, and never behind the clock. Closing a few blocks
// early is harmless under the close margin; closing late is not.
func (s *Service) estimatedHeight(tip uint32) uint32 {
	age, ok := s.tipAge()
	if !ok {
		return tip
	}
	extra := uint64(age / estimatedBlockInterval)
	if sum := uint64(tip) + extra; sum < math.MaxUint32 {
		return uint32(sum)
	}
	return math.MaxUint32
}

// TipStale reports whether the tip header is older than channels.stale_tip_minutes,
// and its age in whole minutes.
func (s *Service) TipStale() (bool, int) {
	age, ok := s.tipAge()
	if !ok {
		return false, 0
	}
	return age > time.Duration(s.config.StaleTipMinutes)*time.Minute, int(age / time.Minute)
}

func errStaleTip() error {
	return coded(CodeUnavailable, errors.New("the node's header tip is stale"))
}
