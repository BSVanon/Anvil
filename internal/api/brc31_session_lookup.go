package api

import (
	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// sessionForWait reads, in one locked operation, what the pre-body gate needs
// about the session a request names: the exact entry, the identity stored in
// it, its state and, while it is certificate-pending, its change signal.
func (m *brc31SessionManager) sessionForWait(nonce string) brc31SessionLookup {
	if nonce == "" {
		return brc31SessionLookup{state: brc31SessionMissing}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry := m.sessions[nonce]
	if entry == nil {
		return brc31SessionLookup{state: brc31SessionMissing}
	}
	lookup := brc31SessionLookup{entry: entry, identity: entry.identity, state: brc31SessionAuthenticated}
	if entry.pending {
		lookup.state = brc31SessionPending
		lookup.changed = entry.changed
	}
	return lookup
}

// stateFor is the current state of the exact session lookup found. A session
// removed since, or replaced by a new session under the same nonce, is
// removed: entries are compared, not nonces. A session that is pending now is
// pending, even if it was authenticated and then returned to pending since
// lookup was taken; lookup.changed is then set to its current change signal,
// so a waiter waits on that.
func (m *brc31SessionManager) stateFor(lookup *brc31SessionLookup) brc31SessionState {
	if lookup.entry == nil {
		return brc31SessionMissing
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	current := m.sessions[lookup.entry.nonce]
	if current != lookup.entry {
		return brc31SessionRemoved
	}
	if current.pending {
		lookup.changed = current.changed
		return brc31SessionPending
	}
	return brc31SessionAuthenticated
}

func (m *brc31SessionManager) pendingSignal(nonce string) (<-chan struct{}, bool) {
	lookup := m.sessionForWait(nonce)
	return lookup.changed, lookup.state == brc31SessionPending
}

func (m *brc31SessionManager) sizes() (sessions, pending int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions), len(m.oldest)
}

func (m *brc31SessionManager) sourceSize(source string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if index := m.sources[source]; index != nil {
		return index.recent.Len()
	}
	return 0
}

// evictionWork is the number of entries examined so far to choose sessions
// to remove at a cap.
func (m *brc31SessionManager) evictionWork() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.evictionVisits
}

// brc31IdentityOf is session's identity normalized as DER hex, or "" when the
// session has none.
func brc31IdentityOf(session *auth.PeerSession) string {
	if session == nil || session.PeerIdentityKey == nil {
		return ""
	}
	return session.PeerIdentityKey.ToDERHex()
}

// sameBRC31Identity reports whether identity is the stored, normalized
// identity. A session with no stored identity matches nothing, as the
// canonical client library refuses a message on a session whose peer identity
// is not established.
func sameBRC31Identity(identity *ec.PublicKey, normalized string) bool {
	return identity != nil && normalized != "" && identity.ToDERHex() == normalized
}
