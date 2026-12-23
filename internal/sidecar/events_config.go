package sidecar

import "time"

// DefaultEventLimits are the journal's built-in limits: the most events kept,
// the longest one is kept, and how many wait for the writer. The node keys
// sidecar.events_max, sidecar.events_retention_days and sidecar.events_queue
// default to them.
func DefaultEventLimits() (max uint64, retention time.Duration, queue int) {
	return eventMaxCount, eventMaxAge, eventQueueCapacity
}

// SetEventLimits replaces the journal limits before the first grant starts a
// worker. A zero value keeps the built-in one. The caller has validated the
// bounds (internal/config).
func (j *Journal) SetEventLimits(max uint64, retention time.Duration, queue int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if max != 0 {
		j.limit = max
	}
	if retention != 0 {
		j.maxAge = retention
	}
	if queue != 0 {
		j.queueCap = queue
	}
}

// EventLimits reports the limits the journal is using.
func (j *Journal) EventLimits() (max uint64, retention time.Duration, queue int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.limit, j.maxAge, j.queueCap
}
