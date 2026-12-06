package headers

import (
	"encoding/binary"
	"fmt"
	"time"
)

// TipTime returns the timestamp in the current tip's header. A node whose
// header sync has stalled can tell how long ago its tip was mined, so a
// consumer can estimate the real chain height instead of trusting the stale
// tip (payment channels, v3.9.1).
func (s *Store) TipTime() (time.Time, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, err := s.db.Get(heightToKey(prefixHeader, s.tip), nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("read tip header: %w", err)
	}
	if len(raw) != 80 {
		return time.Time{}, fmt.Errorf("tip header is %d bytes, want 80", len(raw))
	}
	return time.Unix(int64(binary.LittleEndian.Uint32(raw[68:72])), 0), nil
}
