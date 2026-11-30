package gossip

import "github.com/bsv-blockchain/go-sdk/auth"

// requestCatchUp asks a peer for recent envelopes on topics this node cares about.
func (m *Manager) requestCatchUp(peer *auth.Peer, identity string) {
	seen := make(map[string]struct{})
	var topics []string
	configuredTopics := m.catchUpTopics
	localInterests := m.localInterests
	if m.isClassPeer(identity) {
		configuredTopics = m.classes.receiveTopics(identity)
		localInterests = nil
	}
	for _, topic := range configuredTopics {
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
		if err := m.sendControl(peer, nil, dataRequestControl{Topic: topic, Limit: 50}); err == nil {
			m.noteClassCatchUpRequest(identity, topic)
		}
	}
	if len(topics) > 0 {
		m.logger.Debug("catch-up requested", "topics", topics)
	}
}

// announceInterests sends our topic declarations and connection capabilities.
func (m *Manager) announceInterests(peer *auth.Peer, identity string) error {
	topics := m.interestAnnouncement(identity)
	if err := m.sendControl(peer, nil, interestControl(topics)); err != nil {
		return err
	}
	if m.allowPeerSend(identity, sendHomeRecord) {
		go m.announcePrivateHomes(peer)
	}
	return nil
}

func (m *Manager) interestAnnouncement(identity string) TopicsPayload {
	prefixes := m.localInterests
	if m.isClassPeer(identity) {
		prefixes = m.classes.receiveTopics(identity)
	}
	topics := TopicsPayload{Prefixes: prefixes, Unlisted: m.unlisted}
	if !m.disableDuplicateConvergence {
		topics.Capabilities = []string{exactRemovalCapability}
	}
	return topics
}

// announceSHIP sends all local SHIP registrations to one admitted peer.
func (m *Manager) announceSHIP(peer *auth.Peer, identity string) {
	if m.overlayDir == nil || !m.allowPeerSend(identity, sendSHIP) || m.unlisted && !m.allowlist.isMember(identity) {
		return
	}
	var peers []SHIPPeerInfo
	m.overlayDir.ForEachSHIP(func(identity, domain, nodeName, version, topic string) bool {
		canonical, ok := canonicalIdentity(identity)
		if !ok || m.PeerIsUnlisted(canonical) {
			return true
		}
		peers = append(peers, SHIPPeerInfo{
			IdentityPub: canonical, Domain: domain, NodeName: nodeName, Version: version, Topic: topic,
		})
		return true
	})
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
	var peers []SHIPPeerInfo
	m.overlayDir.ForEachSHIP(func(identity, domain, nodeName, version, topic string) bool {
		canonical, ok := canonicalIdentity(identity)
		if !ok {
			return true
		}
		if _, isLocal := m.localPubkeys[canonical]; isLocal {
			peers = append(peers, SHIPPeerInfo{
				IdentityPub: canonical, Domain: domain, NodeName: nodeName, Version: version, Topic: topic,
			})
		}
		return true
	})
	if len(peers) == 0 {
		return
	}
	payload, err := Encode(MsgSHIPSync, SHIPSyncPayload{Peers: peers})
	if err != nil {
		return
	}
	targets := m.admittedPeers("")
	if m.unlisted {
		targets = m.memberSendPeers("")
	}
	for _, peer := range targets {
		if !m.allowPeerSend(peer.identity, sendSHIP) {
			continue
		}
		_ = m.sendApplication(peer.identity, sendSHIP, peer.peer, peer.identityPK, payload)
	}
}
