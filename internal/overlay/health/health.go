// Package health tracks the overlay node's own lookup-notify error rate so the
// node can flag its own failures — a lookup that cannot index an admitted output
// (e.g. the V1-BEEF parse bug an external dev had to report twice) — via /status
// and `anvil doctor`, instead of the error only ever landing in the logs where
// nobody looks until an outsider complains.
package health

import (
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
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

// SelfTestFailureThreshold is the sustained lookup-indexing failure count
// shared by status, doctor, and the external heartbeat.
const SelfTestFailureThreshold = 10

// Registry accumulates lookup-notify failures keyed by overlay topic. Safe for
// concurrent use.
type Registry struct {
	mu               sync.Mutex
	topics           map[string]*topicStat
	reindexSuggested map[string]struct{}
	indexIncomplete  bool
	quotaSource      func() []TopicQuota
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
	slog.Warn("overlay lookup indexing failed", "error_class", netguard.ErrorClass(err))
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
	SelfTestOK               bool                   `json:"self_test_ok"`
	DeclaredReindexSuggested []string               `json:"declared_reindex_suggested,omitempty"`
	IndexCompletionPending   int                    `json:"index_completion_pending,omitempty"`
	LookupIndexIncomplete    bool                   `json:"-"`
}

func (r *Registry) SetLookupIndexIncomplete(incomplete bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.indexIncomplete = incomplete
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

// TopicQuota is one declared topic's stored size against its quota. Counted is
// false when the node holds no counter for the topic.
type TopicQuota struct {
	Topic   string `json:"topic"`
	Counted bool   `json:"counted"`
	Outputs uint64 `json:"outputs"`
	Bytes   uint64 `json:"bytes"`
	// ChargedBytes is what the quota counts: Bytes plus the allowance for each
	// stored output's record and indexes. Zero (a value built without it)
	// reads as Bytes.
	ChargedBytes uint64 `json:"charged_bytes"`
	// LegacyOutputs is how many of Outputs were stored before the per-output
	// allowance began; the quota counts them by their BEEF bytes alone.
	LegacyOutputs       uint64 `json:"legacy_outputs"`
	QuotaBytes          int64  `json:"quota_bytes"`
	IndexQuotaRefusals  uint64 `json:"index_quota_refusals"`
	StoredBytesRefusals uint64 `json:"stored_bytes_refusals"`
}

// counted is the bytes the quota is measured on.
func (q TopicQuota) counted() uint64 { return max(q.Bytes, q.ChargedBytes) }

// OverQuota reports whether the topic's stored bytes are at or over its quota.
func (q TopicQuota) OverQuota() bool {
	return q.Counted && q.QuotaBytes > 0 && q.counted() >= uint64(q.QuotaBytes)
}

// UsedPercent reports stored-byte usage as a whole percentage. An uncounted
// topic and a disabled quota both report zero.
func (q TopicQuota) UsedPercent() int {
	if !q.Counted || q.QuotaBytes <= 0 {
		return 0
	}
	quota := uint64(q.QuotaBytes)
	used := q.counted()
	whole, remainder := used/quota, used%quota
	const maxInt = int(^uint(0) >> 1)
	if whole > uint64(maxInt)/100 {
		return maxInt
	}
	return int(whole*100 + remainder*100/quota)
}

// MarshalJSON keeps the operator storage representation explicit while the
// percentage remains derived from the authoritative bytes and quota values.
func (q TopicQuota) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Topic               string `json:"topic"`
		Counted             bool   `json:"counted"`
		Outputs             uint64 `json:"outputs"`
		Bytes               uint64 `json:"bytes"`
		ChargedBytes        uint64 `json:"charged_bytes"`
		LegacyOutputs       uint64 `json:"legacy_outputs"`
		QuotaBytes          int64  `json:"quota_bytes"`
		UsedPercent         int    `json:"used_percent"`
		IndexQuotaRefusals  uint64 `json:"index_quota_refusals"`
		StoredBytesRefusals uint64 `json:"stored_bytes_refusals"`
	}{q.Topic, q.Counted, q.Outputs, q.Bytes, q.counted(), q.LegacyOutputs, q.QuotaBytes, q.UsedPercent(), q.IndexQuotaRefusals, q.StoredBytesRefusals})
}

// SetDeclaredQuotaSource installs the live reader of every declared topic's
// stored size. The operator routes and the doctor read it; /status does not.
func (r *Registry) SetDeclaredQuotaSource(source func() []TopicQuota) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.quotaSource = source
}

// DeclaredQuotas returns the declared topics' stored sizes sorted by topic, and
// false when no source is installed.
func (r *Registry) DeclaredQuotas() ([]TopicQuota, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	source := r.quotaSource
	r.mu.Unlock()
	if source == nil {
		return nil, false
	}
	quotas := append([]TopicQuota(nil), source()...)
	sort.Slice(quotas, func(i, j int) bool { return quotas[i].Topic < quotas[j].Topic })
	return quotas, true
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
	out := Snapshot{SelfTestOK: true, LookupIndexIncomplete: r.indexIncomplete}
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
	out.SelfTestOK = out.RecentTotal < SelfTestFailureThreshold
	return out
}

// Reset clears all counters (tests).
func (r *Registry) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.topics = make(map[string]*topicStat)
	r.reindexSuggested = nil
	r.indexIncomplete = false
}
