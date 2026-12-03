package api

import (
	"container/heap"
	"container/list"
	"errors"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
)

const (
	defaultBRC31PendingSessionTTL = 5 * time.Minute
	defaultBRC31MaxSessions       = 100_000
	brc31SourceBindingTTL         = time.Minute
	brc31UnattributedSource       = "\x00unattributed"
)

type brc31SessionState uint8

const (
	brc31SessionMissing brc31SessionState = iota
	brc31SessionPending
	brc31SessionAuthenticated
	brc31SessionRemoved
)

type brc31SessionLookup struct {
	entry    *brc31SessionEntry
	identity string
	state    brc31SessionState
	changed  <-chan struct{}
}

// brc31SessionManager supplies the middleware's SDK session manager. Every
// lifecycle index is maintained as sessions change, so add, touch, remove and
// the choice of a session to remove are O(1) or O(log n) under mu; no path
// walks the sessions while holding it (brc31_session_evict.go).
//
// Each session counts against a source: the client key of the initial
// handshake request that created it (bindInitialSource), or the one shared
// unattributed source when that request had no per-client key. A source holds
// at most maxSessionsPerSource sessions and the node at most maxSessions. An
// identity claimed by sessions' initial requests holds at most
// maxSessionsPerIdentity.
type brc31SessionManager struct {
	inner                  *auth.DefaultSessionManager
	memberAllowed          map[string]struct{}
	memberProofs           map[string]string
	pendingTTL             time.Duration
	maxSessions            int
	maxSessionsPerSource   int
	maxSessionsPerIdentity int

	mu              sync.RWMutex
	sessions        map[string]*brc31SessionEntry
	sources         map[string]*brc31SourceSessions
	largest         brc31SourceHeap // sources by sessions held
	unprovenSources brc31SourceHeap // sources by unproven sessions held
	seq             uint64
	identities      map[string]*brc31IdentitySessions
	recent          list.List
	oldest          brc31PendingHeap
	bindings        map[string]*brc31SourceBinding
	oldestBinding   brc31SourceBindingHeap
	evictionVisits  int64 // entries examined to choose a session to remove
	stop            chan struct{}
	done            chan struct{}
	stopped         sync.Once
}

func (m *brc31SessionManager) managedSessionCopy(session *auth.PeerSession) *auth.PeerSession {
	if session == nil {
		return nil
	}
	managed := *session
	return &managed
}

func (m *brc31SessionManager) setAllowedMembers(allowed []string) {
	m.memberAllowed = make(map[string]struct{}, len(allowed))
	for _, raw := range allowed {
		if key := normalizedMemberKey(raw); key != "" {
			m.memberAllowed[key] = struct{}{}
		}
	}
}

// newBRC31SessionManager builds the manager. The optional caps are the
// per-source and then the per-identity session caps; one not given, or not
// positive, takes its default (brc31DefaultPerSource, brc31DefaultPerIdentity).
func newBRC31SessionManager(pendingTTL time.Duration, maxSessions int, caps ...int) *brc31SessionManager {
	if pendingTTL <= 0 {
		pendingTTL = defaultBRC31PendingSessionTTL
	}
	if maxSessions <= 0 {
		maxSessions = defaultBRC31MaxSessions
	}
	maxPerSource := brc31DefaultPerSource(maxSessions)
	if len(caps) > 0 && caps[0] > 0 {
		maxPerSource = min(caps[0], maxSessions)
	}
	maxPerIdentity := brc31DefaultPerIdentity(maxSessions)
	if len(caps) > 1 && caps[1] > 0 {
		maxPerIdentity = min(caps[1], maxSessions)
	}
	m := &brc31SessionManager{
		inner:                  auth.NewSessionManager(),
		pendingTTL:             pendingTTL,
		maxSessions:            maxSessions,
		maxSessionsPerSource:   maxPerSource,
		maxSessionsPerIdentity: maxPerIdentity,
		sessions:               make(map[string]*brc31SessionEntry),
		memberAllowed:          make(map[string]struct{}),
		memberProofs:           make(map[string]string),
		sources:                make(map[string]*brc31SourceSessions),
		identities:             make(map[string]*brc31IdentitySessions),
		bindings:               make(map[string]*brc31SourceBinding),
		stop:                   make(chan struct{}),
		done:                   make(chan struct{}),
	}
	m.unprovenSources, m.largest = newBRC31SourceHeaps()
	heap.Init(&m.oldest)
	heap.Init(&m.oldestBinding)
	go m.expirePendingSessions()
	return m
}

func (m *brc31SessionManager) Close() {
	m.stopped.Do(func() { close(m.stop) })
	<-m.done
}

func (m *brc31SessionManager) AddSession(session *auth.PeerSession) error {
	if session == nil || session.SessionNonce == "" {
		return errors.New("invalid session: sessionNonce is required to add a session")
	}
	managed := m.managedSessionCopy(session)
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.sessions[managed.SessionNonce]; current != nil {
		m.removeLocked(current)
	}
	source := m.takeSourceBindingLocked(managed.PeerIdentityKey, managed.PeerNonce, time.Now())
	m.makeRoomLocked(source)
	if err := m.inner.AddSession(managed); err != nil {
		return err
	}
	m.addLocked(managed, source)
	return nil
}

func (m *brc31SessionManager) UpdateSession(session *auth.PeerSession) {
	if session == nil || session.SessionNonce == "" {
		return
	}
	managed := m.managedSessionCopy(session)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateLocked(managed)
}

func (m *brc31SessionManager) updateLocked(managed *auth.PeerSession) {
	entry := m.sessions[managed.SessionNonce]
	if entry == nil {
		return
	}
	m.inner.UpdateSession(managed)
	entry.session = managed
	// The SDK writes the session's identity before it calls UpdateSession, on
	// this goroutine; keep the copy readers compare under mu.
	m.moveIdentityLocked(entry, brc31IdentityOf(managed))
	m.recent.MoveToFront(entry.recent)
	entry.sourceIndex.recent.MoveToFront(entry.sourceRecent)
	m.seq++
	entry.touched = m.seq
	m.sourceChangedLocked(entry.sourceIndex)
	switch {
	case managed.IsAuthenticated && entry.pending:
		m.deletePendingLocked(entry)
	case !managed.IsAuthenticated && !entry.pending:
		m.addPendingLocked(entry)
	}
}

func (m *brc31SessionManager) GetSession(identifier string) (*auth.PeerSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, err := m.inner.GetSession(identifier)
	if err != nil {
		return nil, err
	}
	return m.managedSessionCopy(session), nil
}

func (m *brc31SessionManager) RemoveSession(session *auth.PeerSession) {
	if session == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry := m.sessions[session.SessionNonce]; entry != nil {
		m.removeLocked(entry)
		return
	}
	m.inner.RemoveSession(session)
}

func (m *brc31SessionManager) HasSession(identifier string) bool {
	return m.inner.HasSession(identifier)
}

func (m *brc31SessionManager) ClaimMessageNonce(sessionNonce, messageNonce string) bool {
	return m.inner.ClaimMessageNonce(sessionNonce, messageNonce)
}

func (m *brc31SessionManager) ClaimInitialRequestNonce(identityKey, initialNonce string) bool {
	return m.inner.ClaimInitialRequestNonce(identityKey, initialNonce)
}

func (m *brc31SessionManager) addLocked(session *auth.PeerSession, source string) {
	if source == "" {
		source = brc31UnattributedSource
	}
	index := m.sources[source]
	if index == nil {
		index = &brc31SourceSessions{heapIndex: -1, unprovenHeapIndex: -1}
		m.sources[source] = index
	}
	entry := &brc31SessionEntry{
		session:      session,
		nonce:        session.SessionNonce,
		identity:     brc31IdentityOf(session),
		source:       source,
		sourceIndex:  index,
		pendingIndex: -1,
		seq:          m.seq + 1,
		touched:      m.seq + 1,

		identityHeapIndex: -1,
	}
	m.seq++
	entry.recent = m.recent.PushFront(entry)
	entry.sourceRecent = index.recent.PushFront(entry)
	m.sessions[entry.nonce] = entry
	entry.unprovenElem = index.unproven.PushBack(entry)
	m.sourceChangedLocked(index)
	if !session.IsAuthenticated {
		m.addPendingLocked(entry)
	}
}

// addPendingLocked marks entry certificate-pending from now, with a fresh
// change signal for the requests that wait on it.
func (m *brc31SessionManager) addPendingLocked(entry *brc31SessionEntry) {
	entry.pending = true
	entry.added = time.Now()
	entry.changed = make(chan struct{})
	entry.sourcePending = entry.sourceIndex.pending.PushBack(entry)
	heap.Push(&m.oldest, entry)
}

func (m *brc31SessionManager) removeLocked(entry *brc31SessionEntry) {
	if entry == nil || m.sessions[entry.nonce] != entry {
		return
	}
	m.inner.RemoveSession(entry.session)
	delete(m.sessions, entry.nonce)
	delete(m.memberProofs, entry.nonce)
	if entry.pending {
		m.deletePendingLocked(entry)
	}
	m.recent.Remove(entry.recent)
	entry.sourceIndex.recent.Remove(entry.sourceRecent)
	if entry.unprovenElem != nil {
		entry.sourceIndex.unproven.Remove(entry.unprovenElem)
		entry.unprovenElem = nil
	}
	if entry.sourceIndex.recent.Len() == 0 {
		m.largest.remove(entry.sourceIndex)
		m.unprovenSources.remove(entry.sourceIndex)
		delete(m.sources, entry.source)
	} else {
		m.sourceChangedLocked(entry.sourceIndex)
	}
	m.detachIdentityLocked(entry)
}

func (m *brc31SessionManager) deletePendingLocked(entry *brc31SessionEntry) {
	if !entry.pending {
		return
	}
	entry.pending = false
	if entry.pendingIndex >= 0 {
		heap.Remove(&m.oldest, entry.pendingIndex)
	}
	if entry.sourcePending != nil {
		entry.sourceIndex.pending.Remove(entry.sourcePending)
		entry.sourcePending = nil
	}
	close(entry.changed)
}

func (m *brc31SessionManager) expirePendingSessions() {
	interval := min(m.pendingTTL, brc31SourceBindingTTL, time.Minute)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer close(m.done)
	for {
		select {
		case now := <-ticker.C:
			for m.expireOne(now) {
			}
		case <-m.stop:
			return
		}
	}
}

func (m *brc31SessionManager) expireOne(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.oldest) > 0 && !m.oldest[0].added.Add(m.pendingTTL).After(now) {
		m.removeLocked(m.oldest[0])
		return true
	}
	if len(m.oldestBinding) > 0 && !m.oldestBinding[0].expires.After(now) {
		m.deleteBindingLocked(m.oldestBinding[0])
		return true
	}
	return false
}

var _ auth.SessionManager = (*brc31SessionManager)(nil)
var _ auth.NonceClaimer = (*brc31SessionManager)(nil)
