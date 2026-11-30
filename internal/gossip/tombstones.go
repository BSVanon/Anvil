package gossip

import (
	"container/list"
	"time"
)

const (
	identityRemovalTTL  = 24 * time.Hour
	maxIdentityRemovals = 4096
)

type identityRemoval struct {
	seq uint64
	at  time.Time
}

type identityRemovalOrder struct {
	oldest    *list.List
	positions map[string]*list.Element
}

func newIdentityRemovalOrder() *identityRemovalOrder {
	return &identityRemovalOrder{
		oldest:    list.New(),
		positions: make(map[string]*list.Element),
	}
}

// recordIdentityRemovalLocked records identity-scoped removal barriers only.
// The caller holds m.mu.
func (m *Manager) recordIdentityRemovalLocked(identity string, seq uint64, now time.Time) {
	if !isCompressedKeyHex(identity) {
		return
	}
	m.pruneIdentityRemovalsLocked(now)
	if position := m.identityRemovalAge.positions[identity]; position != nil {
		m.identityRemovalAge.oldest.MoveToBack(position)
	} else {
		if len(m.identityRemovalSeq) >= maxIdentityRemovals {
			m.evictOldestIdentityRemovalLocked()
		}
		m.identityRemovalAge.positions[identity] = m.identityRemovalAge.oldest.PushBack(identity)
	}
	m.identityRemovalSeq[identity] = identityRemoval{seq: seq, at: now}
}

// identityRemovedBeforeLocked reports whether a connection predates an active
// removal barrier. The caller holds m.mu.
func (m *Manager) identityRemovedBeforeLocked(identity string, connectionID uint64, now time.Time) bool {
	m.pruneIdentityRemovalsLocked(now)
	removal, ok := m.identityRemovalSeq[identity]
	return ok && connectionID != 0 && connectionID <= removal.seq
}

func (m *Manager) pruneIdentityRemovalsLocked(now time.Time) {
	for {
		oldest := m.identityRemovalAge.oldest.Front()
		if oldest == nil {
			return
		}
		identity := oldest.Value.(string)
		removal, ok := m.identityRemovalSeq[identity]
		if ok && now.Sub(removal.at) < identityRemovalTTL {
			return
		}
		m.evictOldestIdentityRemovalLocked()
	}
}

func (m *Manager) evictOldestIdentityRemovalLocked() {
	oldest := m.identityRemovalAge.oldest.Front()
	if oldest == nil {
		return
	}
	identity := oldest.Value.(string)
	delete(m.identityRemovalSeq, identity)
	delete(m.identityRemovalAge.positions, identity)
	m.identityRemovalAge.oldest.Remove(oldest)
}
