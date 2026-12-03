package api

import "container/list"

// makeRoomLocked frees a place for a new session from source.
//
// At the source's cap it removes that source's own oldest pending session,
// otherwise its own least recently used one. Then, at the node's cap, it
// removes the oldest unproven session of the source holding the most unproven
// sessions: a session no signed message has verified through is the cheapest
// thing for anyone to open, so it goes first, and the source holding the most
// of them gives one up, so a client that fills its own sources cannot push out
// another source's sessions while a larger source exists. Only when no
// unproven session exists does it take the least recently used session of the
// largest source.
//
// Each choice reads the head of a maintained index (the source's lists, the
// source heaps), so it examines at most one entry; heap maintenance on removal
// is O(log n).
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
