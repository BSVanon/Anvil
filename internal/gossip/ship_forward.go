package gossip

import (
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// defaultSHIPForwardWindow bounds how often this node relays one SHIP entry.
// It stays well under the 45-minute re-announce interval, so refreshes still
// travel several hops, and well above the time a sync takes to cross a cycle.
const defaultSHIPForwardWindow = 10 * time.Minute

const maxSHIPForwarded = 10000 // matches the default cap for the other gossip dedup sets

func (m *Manager) storeAndSelectSHIP(entries []SHIPPeerInfo, origins ...envelope.Origin) (int, []SHIPPeerInfo) {
	m.presenceMu.RLock()
	defer m.presenceMu.RUnlock()
	origin := envelope.MemberOrigin()
	if len(origins) > 0 {
		origin = origins[0]
	}

	added := 0
	forward := make([]SHIPPeerInfo, 0, len(entries))
	now := time.Now()
	for _, entry := range entries {
		if entry.IdentityPub == "" || entry.Domain == "" || entry.Topic == "" {
			continue
		}
		canonical, ok := canonicalIdentity(entry.IdentityPub)
		if !ok || m.peerUnlisted(canonical) || m.isLocalSHIPIdentity(canonical) {
			continue
		}
		entry.IdentityPub = canonical
		// The directory refresh happens for every valid arrival, even when the
		// forwarding window suppresses that entry on this pass.
		var err error
		if directory, ok := m.overlayDir.(shipOriginDirectory); ok {
			err = directory.AddSHIPPeerFromGossipOrigin(canonical, entry.Domain, entry.NodeName, entry.Version, entry.Topic, origin)
		} else {
			err = m.overlayDir.AddSHIPPeerFromGossip(canonical, entry.Domain, entry.NodeName, entry.Version, entry.Topic)
		}
		if err == nil {
			added++
			if m.markSHIPForwarded(entry, now) {
				forward = append(forward, entry)
			}
		}
		if entry.Version != "" {
			m.mu.Lock()
			if peer, ok := m.peers[canonical]; ok {
				peer.Version = entry.Version
			}
			m.mu.Unlock()
		}
	}
	return added, forward
}

// isLocalSHIPIdentity reports whether identity is one of this node's own keys:
// its node identity or a configured local app key. A SHIP entry is an
// unsigned claim, so a peer's claim naming one of these keys is never stored
// or forwarded: this node registers its own entries directly, and a remote
// claim would replace this node's real address with the peer's choice, then
// carry it onward as this node's own (local keys travel at the public floor).
func (m *Manager) isLocalSHIPIdentity(identity string) bool {
	if identity == "" {
		return false
	}
	if _, local := m.localPubkeys[identity]; local {
		return true
	}
	return identity == m.localIdentity
}

// forwardSHIPToAll forwards SHIP sync to all peers except the sender.
func (m *Manager) forwardSHIPToAll(senderPK string, payload SHIPSyncPayload) {
	m.presenceMu.RLock()
	defer m.presenceMu.RUnlock()

	entries := m.forwardedSHIPEgressEntries(payload.Peers)
	if len(entries) == 0 {
		return
	}
	targets := m.admittedPeers(senderPK)
	if m.unlisted {
		targets = m.memberSendPeers(senderPK)
	}
	for _, peer := range targets {
		selected := m.selectSHIPForDestination(entries, peer.identity)
		if len(selected) == 0 {
			continue
		}
		encoded, err := Encode(MsgSHIPSync, SHIPSyncPayload{Peers: selected})
		if err != nil {
			continue
		}
		_ = m.sendApplication(peer.identity, sendSHIP, peer.peer, peer.identityPK, encoded)
	}
}

// markSHIPForwarded reports whether entry has not been forwarded during this
// manager's forwarding window. Directory writes happen before this check, so
// duplicate refreshes still update LastSeen even when they are not relayed.
func (m *Manager) markSHIPForwarded(entry SHIPPeerInfo, now time.Time) bool {
	if strings.EqualFold(entry.IdentityPub, m.localIdentity) {
		return false
	}
	key := shipForwardKey(entry)
	m.shipForwardMu.Lock()
	defer m.shipForwardMu.Unlock()
	if last, ok := m.shipForwarded[key]; ok && now.Sub(last) < m.shipForwardWindow {
		return false
	}
	if len(m.shipForwarded) >= maxSHIPForwarded {
		m.evictSHIPForwardedLocked(now)
	}
	m.shipForwarded[key] = now
	return true
}

func shipForwardKey(entry SHIPPeerInfo) string {
	return strings.Join([]string{
		entry.Topic,
		entry.IdentityPub,
		entry.Domain,
		entry.NodeName,
		entry.Version,
	}, "|")
}

// evictSHIPForwardedLocked first removes entries whose suppression window has
// elapsed, then trims to half the hard cap if the map is still full. The
// second pass mirrors the bounded seen-set eviction and prevents adversarial
// unique registrations from growing process memory without bound.
func (m *Manager) evictSHIPForwardedLocked(now time.Time) {
	for key, forwardedAt := range m.shipForwarded {
		if now.Sub(forwardedAt) >= m.shipForwardWindow {
			delete(m.shipForwarded, key)
		}
	}
	if len(m.shipForwarded) < maxSHIPForwarded {
		return
	}
	for key := range m.shipForwarded {
		delete(m.shipForwarded, key)
		if len(m.shipForwarded) <= maxSHIPForwarded/2 {
			break
		}
	}
}
