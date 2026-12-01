package api

import "container/list"

// makeRoomLocked frees a place for a new session from source. At the source's
// cap it removes that source's own oldest pending session, otherwise its own
// least recently used one, never another source's. Then, at the node's cap,
// it removes the oldest pending session, otherwise the least recently used.
//
// Each choice reads the head of a maintained index (the source's pending and
// recency lists, the pending heap, the recency list), so it examines at most
// one entry; heap maintenance on removal is O(log n).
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
	if len(m.oldest) > 0 {
		m.evictionVisits++
		return m.oldest[0]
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
