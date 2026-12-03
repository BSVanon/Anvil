package api

import (
	"container/heap"
	"container/list"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type brc31SessionEntry struct {
	session       *auth.PeerSession
	nonce         string
	identity      string // the session's PeerIdentityKey as DER hex, read under mu
	source        string
	sourceIndex   *brc31SourceSessions
	added         time.Time
	changed       chan struct{}
	pending       bool
	pendingIndex  int
	recent        *list.Element
	sourceRecent  *list.Element
	sourcePending *list.Element

	seq               uint64 // creation order
	touched           uint64 // recency, from the same counter
	proven            bool   // a signed message from the identity has verified through it
	unprovenElem      *list.Element
	identityIndex     *brc31IdentitySessions
	identityHeapIndex int
}

type brc31SourceSessions struct {
	recent   list.List
	pending  list.List
	unproven list.List // sessions no signed message has verified through, oldest first

	heapIndex         int // position in the manager's largest-source heap, -1 if none
	unprovenHeapIndex int // position in its most-unproven-source heap, -1 if none
}

func entryFromElement(element *list.Element) *brc31SessionEntry {
	if element == nil {
		return nil
	}
	return element.Value.(*brc31SessionEntry)
}

type brc31PendingHeap []*brc31SessionEntry

func (h brc31PendingHeap) Len() int           { return len(h) }
func (h brc31PendingHeap) Less(i, j int) bool { return h[i].added.Before(h[j].added) }
func (h brc31PendingHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].pendingIndex, h[j].pendingIndex = i, j
}
func (h *brc31PendingHeap) Push(value any) {
	entry := value.(*brc31SessionEntry)
	entry.pendingIndex = len(*h)
	*h = append(*h, entry)
}
func (h *brc31PendingHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	last.pendingIndex = -1
	*h = old[:len(old)-1]
	return last
}

type brc31SourceBinding struct {
	key     string
	source  string
	expires time.Time
	index   int
}

type brc31SourceBindingHeap []*brc31SourceBinding

func (h brc31SourceBindingHeap) Len() int           { return len(h) }
func (h brc31SourceBindingHeap) Less(i, j int) bool { return h[i].expires.Before(h[j].expires) }
func (h brc31SourceBindingHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *brc31SourceBindingHeap) Push(value any) {
	binding := value.(*brc31SourceBinding)
	binding.index = len(*h)
	*h = append(*h, binding)
}
func (h *brc31SourceBindingHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	last.index = -1
	*h = old[:len(old)-1]
	return last
}

func brc31BindingKey(identity *ec.PublicKey, peerNonce string) string {
	if identity == nil || peerNonce == "" {
		return ""
	}
	return identity.ToDERHex() + "\x00" + peerNonce
}

// bindInitialSource records, for the initial handshake request in flight,
// the source the session it creates counts against. The SDK creates that
// session with the request's identity and initial nonce as its
// PeerIdentityKey and PeerNonce, and AddSession takes the binding. The first
// binder of a key keeps it until it expires. The returned binding, nil when
// none was made, is passed to unbindInitialSource when the request ends, so a
// binding outlives its request only if the request never returns; the map is
// bounded by maxSessions and each binding expires after
// brc31SourceBindingTTL.
func (m *brc31SessionManager) bindInitialSource(identity *ec.PublicKey, peerNonce, source string) *brc31SourceBinding {
	key := brc31BindingKey(identity, peerNonce)
	if key == "" || source == "" {
		return nil
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.bindings[key]; current != nil {
		if current.expires.After(now) {
			return nil
		}
		m.deleteBindingLocked(current)
	}
	if len(m.bindings) >= m.maxSessions && len(m.oldestBinding) > 0 {
		m.deleteBindingLocked(m.oldestBinding[0])
	}
	binding := &brc31SourceBinding{key: key, source: source, expires: now.Add(brc31SourceBindingTTL), index: -1}
	m.bindings[key] = binding
	heap.Push(&m.oldestBinding, binding)
	return binding
}

// unbindInitialSource drops binding if no session has taken it.
func (m *brc31SessionManager) unbindInitialSource(binding *brc31SourceBinding) {
	if binding == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleteBindingLocked(binding)
}

func (m *brc31SessionManager) takeSourceBindingLocked(identity *ec.PublicKey, peerNonce string, now time.Time) string {
	key := brc31BindingKey(identity, peerNonce)
	binding := m.bindings[key]
	if binding == nil {
		return brc31UnattributedSource
	}
	m.deleteBindingLocked(binding)
	if !binding.expires.After(now) {
		return brc31UnattributedSource
	}
	return binding.source
}

func (m *brc31SessionManager) deleteBindingLocked(binding *brc31SourceBinding) {
	if binding == nil || m.bindings[binding.key] != binding {
		return
	}
	delete(m.bindings, binding.key)
	if binding.index >= 0 {
		heap.Remove(&m.oldestBinding, binding.index)
	}
}
