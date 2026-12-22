// Package gaspstatus tracks the node's GASP federation-sync state so the legacy
// /overlay/query handler can tell a client HOW CURRENT + COMPLETE this node's
// overlay view is.
//
// An overlay lookup is local-only: a 200-empty answer means "no match in this
// node's local index", which is only trustworthy as "genuinely absent" once the
// node has completed at least one federation sync. A cold-started, mid-sync, or
// sync-disabled node returns the same empty answer for a token that exists
// elsewhere in the mesh. This tracker exposes exactly the state needed to tell
// those apart — surfaced as X-Overlay-* response headers on /overlay/query so a
// caller (e.g. a wallet making a funds-safety mint/no-mint decision) can gate on
// it atomically with the answer it acts on.
package gaspstatus

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxOversizeSamples    = 16
	maxUnavailableSamples = 16
)

// Snapshot is an immutable view of GASP sync state at a point in time.
type Snapshot struct {
	Enabled         bool  // federation sync is wired + running on this node
	InitialSyncDone bool  // at least one GASP cycle has completed successfully since boot
	LastSyncUnix    int64 // unix seconds of the last successful sync; 0 = never
	IntervalSecs    int   // configured sync cadence (for a caller's freshness gate)
}

// Tracker is a concurrency-safe holder of GASP sync state: the sync loop records
// outcomes, readers take Snapshots. Safe for concurrent use.
type Tracker struct {
	mu               sync.RWMutex
	snap             Snapshot
	topicsDone       map[string]struct{}
	now              func() time.Time
	refusals         map[string]string
	oversize         map[string]string
	oversizeOrder    []string
	oversizeCount    uint64
	unavailable      map[string]string
	unavailableOrder []string
	unavailableCount uint64
	fallbackStalls   map[string]struct{}
	backingOff       int
}

// New returns a tracker for a node whose sync cadence is intervalSecs. It starts
// DISABLED: call MarkEnabled once the sync loop is actually launched. A node with
// federation sync gated off therefore reports Enabled=false, so its empty answers
// are never mistaken for a settled, mesh-complete view.
func New(intervalSecs int) *Tracker {
	return newWithClock(intervalSecs, time.Now)
}

func newWithClock(intervalSecs int, now func() time.Time) *Tracker {
	return &Tracker{
		snap: Snapshot{IntervalSecs: intervalSecs}, now: now, topicsDone: make(map[string]struct{}),
		refusals: make(map[string]string), oversize: make(map[string]string),
		unavailable: make(map[string]string),
	}
}

// MarkEnabled records that the GASP sync loop is running on this node.
func (t *Tracker) MarkEnabled() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.snap.Enabled = true
}

// RecordSuccess marks a completed sync cycle: it sets InitialSyncDone and stamps
// the time. A cycle that reached the federation without error counts even if it
// pulled nothing new — the node's view is then as complete as the federation
// offers. Once set, InitialSyncDone stays set (a later transient failure does not
// un-populate the index); staleness is instead conveyed by LastSyncUnix aging
// against IntervalSecs.
func (t *Tracker) RecordSuccess() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.snap.InitialSyncDone = true
	t.snap.LastSyncUnix = t.now().Unix()
}

// Snapshot returns the current state.
func (t *Tracker) Snapshot() Snapshot {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.snap
}

// RecordPeerRefusal retains the stable refusal code for an authenticated named
// peer until a later run reaches that peer without the refusal.
func (t *Tracker) RecordPeerRefusal(peer, code string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refusals[peer] = code
}

// ClearPeerRefusal clears a previously retained named-peer refusal.
func (t *Tracker) ClearPeerRefusal(peer string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.refusals, peer)
}

// PeerRefusalWarning returns a stable, sorted operator warning without any
// response body or internal error detail.
func (t *Tracker) PeerRefusalWarning() string {
	t.mu.RLock()
	items := make([]string, 0, len(t.refusals))
	for peer, code := range t.refusals {
		items = append(items, fmt.Sprintf("%s (%s)", peer, code))
	}
	t.mu.RUnlock()
	if len(items) == 0 {
		return ""
	}
	sort.Strings(items)
	return "named peer member sync refused: " + strings.Join(items, ", ")
}

func (t *Tracker) RecordOversizeSkip(peer, topic, outpoint string) {
	if t == nil {
		return
	}
	key := peer + "\x00" + topic + "\x00" + outpoint
	t.mu.Lock()
	t.oversizeCount++
	if _, exists := t.oversize[key]; exists {
		for i, ordered := range t.oversizeOrder {
			if ordered == key {
				t.oversizeOrder = append(t.oversizeOrder[:i], t.oversizeOrder[i+1:]...)
				break
			}
		}
	} else if len(t.oversizeOrder) == maxOversizeSamples {
		delete(t.oversize, t.oversizeOrder[0])
		t.oversizeOrder = t.oversizeOrder[1:]
	}
	t.oversize[key] = fmt.Sprintf("%s %s %s", peer, topic, outpoint)
	t.oversizeOrder = append(t.oversizeOrder, key)
	t.mu.Unlock()
}

// RecordUnavailableSkip counts and samples an output that a peer permanently
// refused because its stored node cannot be read.
func (t *Tracker) RecordUnavailableSkip(peer, topic, outpoint string) {
	if t == nil {
		return
	}
	key := peer + "\x00" + topic + "\x00" + outpoint
	t.mu.Lock()
	t.unavailableCount++
	if _, exists := t.unavailable[key]; exists {
		for i, ordered := range t.unavailableOrder {
			if ordered == key {
				t.unavailableOrder = append(t.unavailableOrder[:i], t.unavailableOrder[i+1:]...)
				break
			}
		}
	} else if len(t.unavailableOrder) == maxUnavailableSamples {
		delete(t.unavailable, t.unavailableOrder[0])
		t.unavailableOrder = t.unavailableOrder[1:]
	}
	t.unavailable[key] = fmt.Sprintf("%s %s %s", peer, topic, outpoint)
	t.unavailableOrder = append(t.unavailableOrder, key)
	t.mu.Unlock()
}

// RecordFallbackStall records a canonical fallback stall and reports whether
// this is the first stall for the peer/topic pair. Callers use the result to
// keep the operator warning one-time while still failing every stalled run.
func (t *Tracker) RecordFallbackStall(peer, topic string) bool {
	if t == nil {
		return true
	}
	key := peer + "\x00" + topic
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fallbackStalls == nil {
		t.fallbackStalls = make(map[string]struct{})
	}
	if _, exists := t.fallbackStalls[key]; exists {
		return false
	}
	t.fallbackStalls[key] = struct{}{}
	return true
}

func (t *Tracker) HasOversizeSkip(peer, topic, outpoint string) bool {
	if t == nil {
		return false
	}
	key := peer + "\x00" + topic + "\x00" + outpoint
	t.mu.RLock()
	_, ok := t.oversize[key]
	t.mu.RUnlock()
	return ok
}

// HasUnavailableSkip reports whether this process has already skipped a
// permanently unavailable output for the peer and topic.
func (t *Tracker) HasUnavailableSkip(peer, topic, outpoint string) bool {
	if t == nil {
		return false
	}
	key := peer + "\x00" + topic + "\x00" + outpoint
	t.mu.RLock()
	_, ok := t.unavailable[key]
	t.mu.RUnlock()
	return ok
}

func (t *Tracker) OversizeSkipWarning() string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	items := make([]string, 0, len(t.oversizeOrder))
	for _, key := range t.oversizeOrder {
		items = append(items, t.oversize[key])
	}
	count := t.oversizeCount
	t.mu.RUnlock()
	if len(items) == 0 {
		return ""
	}
	return fmt.Sprintf("named peer member sync skipped %d oversize outputs; recent samples: %s", count, strings.Join(items, ", "))
}

// UnavailableSkipWarning returns the independent permanent-refusal count and
// a bounded set of recent samples.
func (t *Tracker) UnavailableSkipWarning() string {
	if t == nil {
		return ""
	}
	t.mu.RLock()
	items := make([]string, 0, len(t.unavailableOrder))
	for _, key := range t.unavailableOrder {
		items = append(items, t.unavailable[key])
	}
	count := t.unavailableCount
	t.mu.RUnlock()
	if len(items) == 0 {
		return ""
	}
	return fmt.Sprintf("GASP sync skipped %d permanently unavailable outputs; recent samples: %s", count, strings.Join(items, ", "))
}

// SetBackingOffPairs records how many (peer, topic) pairs sat out their backoff
// window in the last sync run. Only the count is kept: no peer or topic is
// named, so the value is safe to show to an operator without exposing which
// members the node syncs with.
func (t *Tracker) SetBackingOffPairs(n int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.backingOff = n
	t.mu.Unlock()
}

// BackingOffPairs is the count the last run recorded.
func (t *Tracker) BackingOffPairs() int {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.backingOff
}

// BackoffWarning is the operator health message for pairs in backoff: a count
// and no names.
func (t *Tracker) BackoffWarning() string {
	n := t.BackingOffPairs()
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("GASP sync: %d peer/topic pair(s) are backing off after failed pulls", n)
}
