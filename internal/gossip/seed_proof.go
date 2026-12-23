package gossip

import "sync"

// seedProofs remembers, per configured seed endpoint, the identity BRC-31
// proved on this node's own dial to it. A reciprocal seed pair converges on
// the socket the lower identity dialed, so the higher identity's own dial can
// end as a duplicate and the connection that stays is inbound; the proof from
// that dial is still this node's own.
type seedProofs struct {
	mu  sync.Mutex
	ids map[string]string
}

// noteSeedDial records the outcome of one dial of a configured seed. An
// identity counts only when the handshake finished and the peer passed this
// node's admission checks (success, or a duplicate resolved after them); any
// other outcome drops what the endpoint proved before.
func (m *Manager) noteSeedDial(endpoint, identity string, proven bool) {
	m.seedProof.mu.Lock()
	defer m.seedProof.mu.Unlock()
	if !proven || identity == "" {
		delete(m.seedProof.ids, endpoint)
		return
	}
	if m.seedProof.ids == nil {
		m.seedProof.ids = make(map[string]string)
	}
	m.seedProof.ids[endpoint] = identity
}

// seedProvenPeers returns the seed dials whose proven identity is connected
// now, in either direction.
func (m *Manager) seedProvenPeers(connected map[string]struct{}) []PeerInfo {
	m.seedProof.mu.Lock()
	defer m.seedProof.mu.Unlock()
	var list []PeerInfo
	for endpoint, identity := range m.seedProof.ids {
		if _, ok := connected[identity]; ok {
			list = append(list, PeerInfo{Identity: identity, Endpoint: endpoint, Outbound: true})
		}
	}
	return list
}
