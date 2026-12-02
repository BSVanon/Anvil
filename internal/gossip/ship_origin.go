package gossip

import "github.com/BSVanon/Anvil/internal/envelope"

type shipOriginDirectory interface {
	ForEachSHIPWithOrigin(func(identity, domain, nodeName, version, topic string, floor envelope.EgressFloor) bool)
	AddSHIPPeerFromGossipOrigin(identity, domain, nodeName, version, topic string, origin envelope.Origin) error
	SHIPFloor(identity, domain, topic string) envelope.EgressFloor
}

type shipEgressEntry struct {
	info  SHIPPeerInfo
	floor envelope.EgressFloor
}

func (m *Manager) allSHIPEgressEntries(localOnly bool) []shipEgressEntry {
	if m.overlayDir == nil {
		return nil
	}
	entries := make([]shipEgressEntry, 0)
	appendEntry := func(identity, domain, nodeName, version, topic string, floor envelope.EgressFloor) bool {
		canonical, ok := canonicalIdentity(identity)
		if !ok || m.PeerIsUnlisted(canonical) {
			return true
		}
		_, local := m.localPubkeys[canonical]
		if localOnly && !local {
			return true
		}
		if local {
			floor = envelope.EgressPublicOK
		}
		entries = append(entries, shipEgressEntry{
			info:  SHIPPeerInfo{IdentityPub: canonical, Domain: domain, NodeName: nodeName, Version: version, Topic: topic},
			floor: floor,
		})
		return true
	}
	if directory, ok := m.overlayDir.(shipOriginDirectory); ok {
		directory.ForEachSHIPWithOrigin(appendEntry)
	} else {
		m.overlayDir.ForEachSHIP(func(identity, domain, nodeName, version, topic string) bool {
			return appendEntry(identity, domain, nodeName, version, topic, envelope.EgressMembersOnly)
		})
	}
	return entries
}

func (m *Manager) forwardedSHIPEgressEntries(entries []SHIPPeerInfo) []shipEgressEntry {
	selected := make([]shipEgressEntry, 0, len(entries))
	directory, hasOrigin := m.overlayDir.(shipOriginDirectory)
	for _, entry := range entries {
		canonical, ok := canonicalIdentity(entry.IdentityPub)
		if !ok || m.peerUnlisted(canonical) {
			continue
		}
		entry.IdentityPub = canonical
		floor := envelope.EgressMembersOnly
		if _, local := m.localPubkeys[canonical]; local {
			floor = envelope.EgressPublicOK
		} else if hasOrigin {
			floor = directory.SHIPFloor(canonical, entry.Domain, entry.Topic)
		}
		selected = append(selected, shipEgressEntry{info: entry, floor: floor})
	}
	return selected
}

// selectSHIPForDestination is the single selection rule shared by initial
// sync, forwarding, and periodic re-announcement.
func (m *Manager) selectSHIPForDestination(entries []shipEgressEntry, identity string) []SHIPPeerInfo {
	selected := make([]SHIPPeerInfo, 0, len(entries))
	for _, entry := range entries {
		if m.allowNonEnvelopePeerSend(identity, sendSHIP, entry.floor) {
			selected = append(selected, entry.info)
		}
	}
	return selected
}
