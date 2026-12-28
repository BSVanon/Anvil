package gossip

import (
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/bsv-blockchain/go-sdk/auth"
)

// requestCatchUp asks a peer for recent envelopes on topics this node cares about.
//
// On testnet it sends nothing until the peer's interest frame has shown its
// network: sendControl, unlike sendApplication, has no gate of its own.
func (m *Manager) requestCatchUp(peer *auth.Peer, identity string) {
	if !m.peerNetworkKnown(identity) {
		return
	}
	seen := make(map[string]struct{})
	var topics []string
	configuredTopics := m.catchUpTopics
	localInterests := m.localInterests
	if m.isClassPeer(identity) {
		configuredTopics = m.classes.receiveTopics(identity)
		localInterests = nil
	}
	if m.envelopeFilter != nil {
		configuredTopics = append(append([]string(nil), configuredTopics...), m.envelopeFilter.BoundEnvelopeTopics()...)
	}
	for _, topic := range configuredTopics {
		if m.envelopeTopicBound(topic) && !m.classTopicAllowed(identity, topic) {
			continue
		}
		if _, ok := seen[topic]; !ok {
			seen[topic] = struct{}{}
			topics = append(topics, topic)
		}
	}
	for _, prefix := range localInterests {
		if prefix == "" {
			continue
		}
		if _, ok := seen[prefix]; !ok {
			seen[prefix] = struct{}{}
			topics = append(topics, prefix)
		}
	}
	for _, topic := range topics {
		if m.envelopeTopicBound(topic) {
			// Each connection gets a bound topic's full catch-up, as after a
			// restart, so a recovery reconnect walks it again.
			roundKey := m.catchUpRoundKey(identity, topic)
			m.mu.Lock()
			delete(m.catchUpRounds, roundKey)
			m.mu.Unlock()
		}
		if err := m.sendControl(peer, nil, dataRequestControl{Topic: topic, Limit: 50}); err == nil {
			m.noteClassCatchUpRequest(identity, topic)
		}
	}
	if len(topics) > 0 {
		m.logger.Debug("catch-up requested", "topic_count", len(topics))
	}
}

// announceInterests sends our topic declarations and connection capabilities.
func (m *Manager) announceInterests(peer *auth.Peer, identity string) error {
	if err := m.sendInterestAnnouncement(peer, identity); err != nil {
		return err
	}
	m.startPrivateHomeAnnounce(peer, identity)
	return nil
}

// startPrivateHomeAnnounce starts the connect-time private-home catch-up for
// one admitted peer when the policy sends home records to it.
func (m *Manager) startPrivateHomeAnnounce(peer *auth.Peer, identity string) {
	if m.allowNonEnvelopePeerSend(identity, sendHomeRecord, envelope.EgressPublicOK) {
		go m.announcePrivateHomes(peer)
	}
}

// sendInterestAnnouncement sends only the interest control frame. It is used
// for daily census rotation so connect-time private-home work is not restarted.
func (m *Manager) sendInterestAnnouncement(peer *auth.Peer, identity string) error {
	return m.sendControl(peer, nil, interestControl(m.interestAnnouncement(identity)))
}

func (m *Manager) interestAnnouncement(identity string) TopicsPayload {
	prefixes := m.localInterests
	if m.isClassPeer(identity) {
		prefixes = m.classes.receiveTopics(identity)
	}
	topics := TopicsPayload{Prefixes: prefixes, Unlisted: m.unlisted, Network: m.announcedNetwork()}
	topics.Census = m.currentCensusTag()
	if !m.disableDuplicateConvergence {
		topics.Capabilities = []string{exactRemovalCapability}
	}
	return topics
}

// announceSHIP sends all local SHIP registrations to one admitted peer.
func (m *Manager) announceSHIP(peer *auth.Peer, identity string) {
	if m.overlayDir == nil || !m.allowNonEnvelopePeerSend(identity, sendSHIP, envelope.EgressPublicOK) || m.unlisted && !m.allowlist.isMember(identity) {
		return
	}
	peers := m.selectSHIPForDestination(m.allSHIPEgressEntries(false), identity)
	if len(peers) == 0 {
		return
	}
	payload, err := Encode(MsgSHIPSync, SHIPSyncPayload{Peers: peers})
	if err == nil {
		_ = m.sendApplication(identity, sendSHIP, peer, nil, payload)
	}
}

// ReannounceToAll sends this node's own SHIP registrations to admitted peers.
func (m *Manager) ReannounceToAll() {
	m.ResyncPrivateHomes()
	if m.overlayDir == nil {
		return
	}
	entries := m.allSHIPEgressEntries(true)
	if len(entries) == 0 {
		return
	}
	targets := m.admittedPeers("")
	if m.unlisted {
		targets = m.memberSendPeers("")
	}
	for _, peer := range targets {
		peers := m.selectSHIPForDestination(entries, peer.identity)
		if len(peers) == 0 {
			continue
		}
		payload, err := Encode(MsgSHIPSync, SHIPSyncPayload{Peers: peers})
		if err != nil {
			continue
		}
		_ = m.sendApplication(peer.identity, sendSHIP, peer.peer, peer.identityPK, payload)
	}
}
