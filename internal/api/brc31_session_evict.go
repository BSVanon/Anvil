package api

import "container/list"

// makeRoomLocked frees a place for a new session from source.
//
// At the source's cap it removes that source's own oldest unproven pending
// session, otherwise its own oldest unproven one, so a client sharing the
// source cannot push out a session a signed message has verified through. Only
// when every session of the source is proven does it take a pending one, and
// then its least recently used. Then, at the node's cap, it
// removes the oldest unproven session of the source holding the most unproven
// sessions: a session no signed message has verified through is the cheapest
// thing for anyone to open, so it goes first, and the source holding the most
// of them gives one up, so a client that fills its own sources cannot push out
// another source's sessions while a larger source exists. Only when no
// unproven session exists does it take the least recently used session of the
// largest source.
//
// Each choice reads the head of a maintained index (the source's lists, the
// source heaps) and examines one entry, except the first step at a source's
// cap, which walks the source's pending list past any proven entries. A proven
// entry in that list is a session proven and then returned to pending, which
// took its owner a signed message and a certificate exchange, so the walk is as
// long as the sessions the source has proven that way (at most its cap), not as
// long as the sessions it can open. Heap maintenance on removal is O(log n).
func (m *brc31SessionManager) makeRoomLocked(source string) {
	if source == "" {
		source = brc31UnattributedSource
	}
	if index := m.sources[source]; index != nil && index.recent.Len() >= m.maxSessionsPerSource {
		m.removeLocked(m.sourceVictimLocked(index))
	}
	if len(m.sessions) >= m.maxSessions {
		m.removeLocked(m.globalVictimLocked())
	}
}

func (m *brc31SessionManager) sourceVictimLocked(index *brc31SourceSessions) *brc31SessionEntry {
	// A pending session is unproven unless it was proven and then returned to
	// pending, which takes a signed message and a certificate exchange, so the
	// walk past proven ones stays short.
	for element := index.pending.Front(); element != nil; element = element.Next() {
		if victim := m.visitLocked(element); !victim.proven {
			return victim
		}
	}
	if victim := m.visitLocked(index.unproven.Front()); victim != nil {
		return victim
	}
	if victim := m.visitLocked(index.pending.Front()); victim != nil {
		return victim
	}
	return m.visitLocked(index.recent.Back())
}

func (m *brc31SessionManager) globalVictimLocked() *brc31SessionEntry {
	if source := m.unprovenSources.top(); source != nil && source.unproven.Len() > 0 {
		return m.visitLocked(source.unproven.Front())
	}
	if source := m.largest.top(); source != nil {
		return m.visitLocked(source.recent.Back())
	}
	return m.visitLocked(m.recent.Back())
}

// visitLocked counts one examined entry and returns it.
func (m *brc31SessionManager) visitLocked(element *list.Element) *brc31SessionEntry {
	if element == nil {
		return nil
	}
	m.evictionVisits++
	return entryFromElement(element)
}
