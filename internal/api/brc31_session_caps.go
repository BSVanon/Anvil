package api

import (
	"container/heap"
)

const defaultBRC31MaxSessionsPerIdentity = 1_000

// brc31DefaultPerSource is the per-source session cap when none is set: a
// tenth of the node's cap, at least 1. Unlike a cap equal to the node's, it
// leaves room for other sources when one fills up.
func brc31DefaultPerSource(maxSessions int) int {
	return max(1, maxSessions/10)
}

// brc31DefaultPerIdentity is the per-identity session cap when none is set.
func brc31DefaultPerIdentity(maxSessions int) int {
	return max(1, min(defaultBRC31MaxSessionsPerIdentity, maxSessions))
}

// brc31IdentitySessions indexes the proven sessions of one identity, oldest
// created first.
//
// The identity on a first handshake request is unsigned, so any client can
// claim any identity, and without certificates the SDK marks that session
// authenticated at once. A claim therefore proves nothing. A session is
// proven only when a signed message from the claimed identity has verified
// through it (markVerified, below). Only proven sessions count toward an
// identity's cap, so a planted claim can neither fill the cap nor push out
// a session its identity really holds.
type brc31IdentitySessions struct {
	proven brc31ProvenHeap
}

// brc31ProvenHeap orders an identity's proven sessions by creation.
type brc31ProvenHeap []*brc31SessionEntry

func (h brc31ProvenHeap) Len() int           { return len(h) }
func (h brc31ProvenHeap) Less(i, j int) bool { return h[i].seq < h[j].seq }
func (h brc31ProvenHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].identityHeapIndex, h[j].identityHeapIndex = i, j
}
func (h *brc31ProvenHeap) Push(value any) {
	entry := value.(*brc31SessionEntry)
	entry.identityHeapIndex = len(*h)
	*h = append(*h, entry)
}
func (h *brc31ProvenHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	last.identityHeapIndex = -1
	*h = old[:len(old)-1]
	return last
}

// brc31SourceHeap is a heap over sources. The manager keeps two: the sources
// holding the most unproven sessions, and the sources holding the most
// sessions. The source to take a session from at the node's cap is found in
// O(1) and kept current in O(log n) as sessions change.
type brc31SourceHeap struct {
	items []*brc31SourceSessions
	less  func(a, b *brc31SourceSessions) bool
	slot  func(*brc31SourceSessions) *int
}

func (h *brc31SourceHeap) Len() int { return len(h.items) }
func (h *brc31SourceHeap) Less(i, j int) bool {
	return h.less(h.items[i], h.items[j])
}
func (h *brc31SourceHeap) Swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	*h.slot(h.items[i]), *h.slot(h.items[j]) = i, j
}
func (h *brc31SourceHeap) Push(value any) {
	index := value.(*brc31SourceSessions)
	*h.slot(index) = len(h.items)
	h.items = append(h.items, index)
}
func (h *brc31SourceHeap) Pop() any {
	last := h.items[len(h.items)-1]
	*h.slot(last) = -1
	h.items = h.items[:len(h.items)-1]
	return last
}

func (h *brc31SourceHeap) top() *brc31SourceSessions {
	if len(h.items) == 0 {
		return nil
	}
	return h.items[0]
}

// fix restores the heap order after index changed; index is pushed when it is
// not in the heap yet.
func (h *brc31SourceHeap) fix(index *brc31SourceSessions) {
	if at := *h.slot(index); at >= 0 {
		heap.Fix(h, at)
		return
	}
	heap.Push(h, index)
}

func (h *brc31SourceHeap) remove(index *brc31SourceSessions) {
	if at := *h.slot(index); at >= 0 {
		heap.Remove(h, at)
	}
}

// newBRC31SourceHeaps builds the two source heaps.
//
// Most unproven first, then the source whose oldest unproven session is
// older. Largest first, then the source whose least recently used session is
// less recent. The tie-breaks make the choice at the node's cap deterministic.
func newBRC31SourceHeaps() (byUnproven, bySize brc31SourceHeap) {
	byUnproven = brc31SourceHeap{
		less: func(a, b *brc31SourceSessions) bool {
			if a.unproven.Len() != b.unproven.Len() {
				return a.unproven.Len() > b.unproven.Len()
			}
			if a.unproven.Len() == 0 {
				return false
			}
			return entryFromElement(a.unproven.Front()).seq < entryFromElement(b.unproven.Front()).seq
		},
		slot: func(s *brc31SourceSessions) *int { return &s.unprovenHeapIndex },
	}
	bySize = brc31SourceHeap{
		less: func(a, b *brc31SourceSessions) bool {
			if a.recent.Len() != b.recent.Len() {
				return a.recent.Len() > b.recent.Len()
			}
			return entryFromElement(a.recent.Back()).touched < entryFromElement(b.recent.Back()).touched
		},
		slot: func(s *brc31SourceSessions) *int { return &s.heapIndex },
	}
	return byUnproven, bySize
}

// sourceChangedLocked restores both heaps after index gained, lost or touched
// a session; index is pushed on its first session.
func (m *brc31SessionManager) sourceChangedLocked(index *brc31SourceSessions) {
	m.largest.fix(index)
	m.unprovenSources.fix(index)
}

// attachProvenLocked adds the proven entry to the index of the identity it
// holds. Holding the identity to its cap, it first removes that identity's
// oldest proven sessions until one place is free. entry is not yet in the
// index, so it is never the one removed.
func (m *brc31SessionManager) attachProvenLocked(entry *brc31SessionEntry) {
	if entry.identity == "" {
		return
	}
	for {
		index := m.identities[entry.identity]
		if index == nil || index.proven.Len() < m.maxSessionsPerIdentity {
			break
		}
		m.removeLocked(index.proven[0])
	}
	index := m.identities[entry.identity]
	if index == nil {
		index = &brc31IdentitySessions{}
		m.identities[entry.identity] = index
	}
	entry.identityIndex = index
	heap.Push(&index.proven, entry)
}

func (m *brc31SessionManager) detachIdentityLocked(entry *brc31SessionEntry) {
	index := entry.identityIndex
	if index == nil {
		return
	}
	heap.Remove(&index.proven, entry.identityHeapIndex)
	entry.identityIndex = nil
	if index.proven.Len() == 0 {
		delete(m.identities, entry.identity)
	}
}

// proveSessionLocked marks entry proven: a signed message from its identity
// has verified through it. It leaves the unproven set and counts toward its
// identity's cap.
func (m *brc31SessionManager) proveSessionLocked(entry *brc31SessionEntry) {
	if entry.proven {
		return
	}
	entry.proven = true
	if entry.unprovenElem != nil {
		entry.sourceIndex.unproven.Remove(entry.unprovenElem)
		entry.unprovenElem = nil
		m.sourceChangedLocked(entry.sourceIndex)
	}
	m.attachProvenLocked(entry)
}

// proveSession marks the session named nonce proven when identity, the one a
// signed message has just verified as, is the identity the session holds. A
// session that holds a different identity is left unproven: the signature
// proves the sender's key, not the claim the session was opened with.
func (m *brc31SessionManager) proveSession(nonce, identity string) {
	if nonce == "" || identity == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry := m.sessions[nonce]; entry != nil && entry.identity == identity {
		m.proveSessionLocked(entry)
	}
}

// moveIdentityLocked re-indexes entry after the SDK changed its identity. A
// proven entry counts toward its new identity from now on, and the identity's
// oldest other proven sessions go until it is within its cap, so the entry
// itself, and the cap, hold.
func (m *brc31SessionManager) moveIdentityLocked(entry *brc31SessionEntry, identity string) {
	if entry.identity == identity {
		return
	}
	m.detachIdentityLocked(entry)
	entry.identity = identity
	if entry.proven {
		m.attachProvenLocked(entry)
	}
}
