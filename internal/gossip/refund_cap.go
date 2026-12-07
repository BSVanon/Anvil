package gossip

import "time"

// refundWindowLen is the rolling window over which store-fault refunds to one
// peer are bounded.
const refundWindowLen = time.Minute

// peerRate tracks token-bucket rate limiting for a single peer.
type peerRate struct {
	tokens       float64
	lastSeen     time.Time
	dropCount    int       // drops since last warn
	lastWarnAt   time.Time // last spam warning sent
	refundWindow           // store-fault refunds this minute
}

// refundWindow counts the refunds given to one peer in the current window. It
// lives inside the peer's rate struct and is guarded by that struct's lock.
type refundWindow struct {
	refunds     int
	refundStart time.Time
}

// allow reports whether one more refund may be given at now, and counts it
// when so. The window restarts a minute after its first refund. At most burst
// refunds are allowed per window; past that the charge stands.
func (w *refundWindow) allow(now time.Time, burst int) bool {
	if w.refundStart.IsZero() || now.Sub(w.refundStart) >= refundWindowLen {
		w.refunds, w.refundStart = 0, now
	}
	if w.refunds >= burst {
		return false
	}
	w.refunds++
	return true
}
