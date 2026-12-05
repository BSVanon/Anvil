package gossip

import (
	"strings"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// homeCopyTargets snapshots the named co-homes a live copy goes to now,
// like snapshotAllowedPeers. Under the same lock it flags every connected
// co-home whose HomeStatus has not arrived yet: the copy may skip it
// (requireCapability) or go out untracked, so that status starts one
// catch-up for what it is owed, even after the connect-time catch-up ran.
func (m *Manager) homeCopyTargets(source string, identities map[string]struct{}, requireCapability bool) []peerSendTarget {
	source = strings.ToLower(source)
	own := m.ownIdentity()
	m.mu.Lock()
	defer m.mu.Unlock()
	targets := make([]peerSendTarget, 0, len(identities))
	for identity := range identities {
		identity = strings.ToLower(identity)
		peer := m.peers[identity]
		if peer == nil || !admittedPrimaryLocked(identity, peer) || identity == source || identity == own ||
			m.allowlist != nil && m.allowlist.enabled() && !m.allowlist.isMember(identity) {
			continue
		}
		if peer.privateHomeVersion == 0 {
			peer.privateHomeStatusOwed = true
		}
		if requireCapability && peer.privateHomeVersion < privateHomeProtocolVersion {
			continue
		}
		targets = append(targets, peerSendTarget{peer: peer.Peer, identityPK: peer.IdentityPK, identity: identity})
	}
	return targets
}

// writtenHomeVersion returns the home protocol version of a peer just
// written to. While its HomeStatus has not arrived (version 0) the write
// could not be tracked or counted, so the status is flagged as owed and its
// arrival starts one catch-up that repeats the write knowing the version.
func (m *Manager) writtenHomeVersion(identity string) int {
	identity = strings.ToLower(identity)
	m.mu.Lock()
	defer m.mu.Unlock()
	peer := m.peers[identity]
	if peer == nil || !admittedPrimaryLocked(identity, peer) {
		return 0
	}
	if peer.privateHomeVersion == 0 {
		peer.privateHomeStatusOwed = true
	}
	return peer.privateHomeVersion
}

// homeCopyWritten records one successful write of a home-copy item. A
// co-home without acknowledgements (version 1) never confirms an item, so
// the successful write is its acknowledgement for every family; for a delete
// marker that lets the marker retire once every current co-home has it.
func (m *Manager) homeCopyWritten(identity, owner string, item HomeCopyItem) {
	if m.writtenHomeVersion(identity) != privateHomeProtocolVersion {
		return
	}
	if debt, ok := prepareHomeCopyDebt(owner, &item); ok {
		m.acknowledgeHomeCopyDebt(debt, identity)
	}
}

// sendHomeCopyItem writes one encoded home-copy item to each target the
// floor allows. A failed write leaves the owner owed to that peer; a
// successful one goes through homeCopyWritten.
func (m *Manager) sendHomeCopyItem(payload []byte, targets []peerSendTarget, owner string,
	floor envelope.EgressFloor, item HomeCopyItem,
) {
	m.forEachTargetConcurrent(targets, func(target peerSendTarget) {
		if !m.allowNonEnvelopeItemSend(target.identity, sendHomeRecord, floor) {
			return
		}
		if m.sendApplication(target.identity, sendHomeRecord, target.peer, target.identityPK, payload) == nil {
			m.homeCopyWritten(target.identity, owner, item)
		} else {
			m.markHomePeerOwed(owner, target.identity, floor)
		}
	})
}
