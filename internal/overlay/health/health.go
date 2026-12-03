// Package health tracks the overlay node's own lookup-notify error rate so the
// node can flag its own failures — a lookup that cannot index an admitted output
// (e.g. the V1-BEEF parse bug an external dev had to report twice) — via /status
// and `anvil doctor`, instead of the error only ever landing in the logs where
// nobody looks until an outsider complains.
package health

import (
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"
)

type loggedLookupError struct{ cause error }

func (e loggedLookupError) Error() string { return "lookup indexing failed" }
func (e loggedLookupError) Unwrap() error { return e.cause }

// MarkLoggedLookupError records that RecordLookupError already emitted the
// raw diagnostic, so an HTTP boundary does not log it again.
func MarkLoggedLookupError(err error) error { return loggedLookupError{cause: err} }

// IsLoggedLookupError reports whether a lookup failure was already warned.
func IsLoggedLookupError(err error) bool {
	var logged loggedLookupError
	return errors.As(err, &logged)
}

// rollingWindow is the "recent" horizon reported alongside since-start totals.
const rollingWindow = time.Hour

// Registry accumulates lookup-notify failures keyed by overlay topic. Safe for
// concurrent use.
type Registry struct {
	mu               sync.Mutex
	topics           map[string]*topicStat
	reindexSuggested map[string]struct{}
}

type topicStat struct {
	total     int64
	recent    []int64 // unix-nano timestamps within the rolling window
	lastErr   string
	lastErrAt int64 // unix seconds
}

// New returns an empty registry.
func New() *Registry { return &Registry{topics: make(map[string]*topicStat)} }

// Default is the process-wide registry the running node records into and /status
// reports from. Tests construct their own via New().
var Default = New()

// RecordLookupError records one lookup-notify (OutputAdmittedByTopic) failure
// for a topic. A nil error or nil receiver is a no-op.
func (r *Registry) RecordLookupError(topic string, err error) {
	if r == nil || err == nil {
		return
	}
	slog.Warn("overlay lookup indexing failed", "topic", topic, "error", err)
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.topics[topic]
	if st == nil {
		st = &topicStat{}
		r.topics[topic] = st
	}
	st.total++
	st.lastErr = "lookup indexing failed"
	st.lastErrAt = now.Unix()
	st.recent = append(pruneOld(st.recent, now), now.UnixNano())
}

// pruneOld drops timestamps older than the rolling window. Input is assumed
// ascending (append-only), so a single leading trim suffices.
func pruneOld(ts []int64, now time.Time) []int64 {
	cutoff := now.Add(-rollingWindow).UnixNano()
	i := 0
	for i < len(ts) && ts[i] < cutoff {
		i++
	}
	return ts[i:]
}

// TopicHealth is the per-topic view exposed to /status + doctor.
type TopicHealth struct {
	Recent1h    int64  `json:"recent_1h"`
	Total       int64  `json:"total"`
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt int64  `json:"last_error_at,omitempty"` // unix seconds
}

// Snapshot is the whole-registry view. Empty (all zero, nil map) when the node
// has had no lookup-notify errors — the healthy steady state.
type Snapshot struct {
	ByTopic                  map[string]TopicHealth `json:"lookup_errors_by_topic,omitempty"`
	RecentTotal              int64                  `json:"lookup_errors_recent_1h"`
	Total                    int64                  `json:"lookup_errors_total"`
	DeclaredReindexSuggested []string               `json:"declared_reindex_suggested,omitempty"`
}

// SetDeclaredReindexSuggested replaces the boot-time namespace warnings.
func (r *Registry) SetDeclaredReindexSuggested(topics []string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reindexSuggested = make(map[string]struct{}, len(topics))
	for _, topic := range topics {
		r.reindexSuggested[topic] = struct{}{}
	}
}

// SuggestDeclaredReindex adds a live namespace warning without replacing boot
// warnings recorded by the same registry.
func (r *Registry) SuggestDeclaredReindex(topic string) {
	if r == nil || topic == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reindexSuggested == nil {
		r.reindexSuggested = make(map[string]struct{})
	}
	r.reindexSuggested[topic] = struct{}{}
}

// Snapshot returns the current counters, pruning the rolling window as it reads.
func (r *Registry) Snapshot() Snapshot {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := Snapshot{}
	if len(r.reindexSuggested) != 0 {
		out.DeclaredReindexSuggested = make([]string, 0, len(r.reindexSuggested))
		for topic := range r.reindexSuggested {
			out.DeclaredReindexSuggested = append(out.DeclaredReindexSuggested, topic)
		}
		sort.Strings(out.DeclaredReindexSuggested)
	}
	if len(r.topics) == 0 {
		return out
	}
	out.ByTopic = make(map[string]TopicHealth, len(r.topics))
	for topic, st := range r.topics {
		st.recent = pruneOld(st.recent, now)
		recent := int64(len(st.recent))
		out.ByTopic[topic] = TopicHealth{
			Recent1h:    recent,
			Total:       st.total,
			LastError:   st.lastErr,
			LastErrorAt: st.lastErrAt,
		}
		out.RecentTotal += recent
		out.Total += st.total
	}
	return out
}

// Reset clears all counters (tests).
func (r *Registry) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.topics = make(map[string]*topicStat)
	r.reindexSuggested = nil
}
