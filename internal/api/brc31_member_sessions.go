package api

import "github.com/bsv-blockchain/go-sdk/auth"

// brc31MemberSessionManager is the SDK view used only by the two member
// routes. The shared session remains certificate-pending; this view reports it
// authenticated only after the SDK has accepted a signed empty certificate
// response from the allowlisted identity.
type brc31MemberSessionManager struct {
	sessions *brc31SessionManager
}

func (m brc31MemberSessionManager) AddSession(session *auth.PeerSession) error {
	return m.sessions.AddSession(session)
}

func (m brc31MemberSessionManager) UpdateSession(session *auth.PeerSession) {
	if session == nil || session.SessionNonce == "" {
		return
	}
	m.sessions.mu.Lock()
	defer m.sessions.mu.Unlock()
	entry := m.sessions.sessions[session.SessionNonce]
	if entry == nil {
		return
	}
	managed := *session
	// A member-route general message may have received an authenticated copy.
	// Never write that route-local bit back into the shared certificate state.
	managed.IsAuthenticated = entry.session.IsAuthenticated
	m.sessions.updateLocked(&managed)
}

func (m brc31MemberSessionManager) GetSession(identifier string) (*auth.PeerSession, error) {
	m.sessions.mu.Lock()
	defer m.sessions.mu.Unlock()
	session, err := m.sessions.inner.GetSession(identifier)
	if err != nil {
		return nil, err
	}
	managed := m.sessions.managedSessionCopy(session)
	if managed == nil || managed.PeerIdentityKey == nil {
		return managed, nil
	}
	identity := normalizedMemberKey(managed.PeerIdentityKey.ToDERHex())
	if m.sessions.memberProofs[managed.SessionNonce] == identity {
		managed.IsAuthenticated = true
	}
	return managed, nil
}

func (m brc31MemberSessionManager) RemoveSession(session *auth.PeerSession) {
	m.sessions.RemoveSession(session)
}

func (m brc31MemberSessionManager) HasSession(identifier string) bool {
	return m.sessions.HasSession(identifier)
}

func (m brc31MemberSessionManager) ClaimMessageNonce(sessionNonce, messageNonce string) bool {
	return m.sessions.ClaimMessageNonce(sessionNonce, messageNonce)
}

func (m brc31MemberSessionManager) ClaimInitialRequestNonce(identityKey, initialNonce string) bool {
	return m.sessions.ClaimInitialRequestNonce(identityKey, initialNonce)
}

func (m *brc31SessionManager) proveAllowedMember(sessionNonce, identity string) bool {
	identity = normalizedMemberKey(identity)
	if identity == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.sessions[sessionNonce]
	if entry == nil || normalizedMemberKey(entry.identity) != identity {
		return false
	}
	if _, allowed := m.memberAllowed[identity]; !allowed {
		return false
	}
	m.memberProofs[sessionNonce] = identity
	return true
}

func (m *brc31SessionManager) isProvenMember(sessionNonce, identity string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.memberProofs[sessionNonce] == normalizedMemberKey(identity)
}

var _ auth.SessionManager = brc31MemberSessionManager{}
