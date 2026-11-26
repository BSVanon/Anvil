package gossip

import (
	"fmt"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// admittedSendPeer is an immutable send snapshot. Application fan-outs use
// these snapshots so no network operation runs under Manager.mu and no socket
// receives application data before identity, allowlist, and bond admission.
type admittedSendPeer struct {
	identity   string
	peer       *auth.Peer
	identityPK *ec.PublicKey
	transport  *ServerWSTransport
}

// admitPeer is the single place, for both inbound and outbound connections,
// that flips a socket from authenticated to admitted. The max_peers cap
// (mesh_cap.go) is enforced here, inside the same critical section that
// decides admission, so two connections racing the last free slot cannot
// both be admitted: whichever reaches this lock second sees the first's
// count and is refused. Returns nil on admission; errDuplicateConnection
// for every pre-existing refusal reason (closed, already replaced,
// unidentified — unchanged from before); errMeshFull when a non-exempt peer
// found the cap full, in which case target has already been closed with
// reasonMeshFull by the time this returns.
func (m *Manager) admitPeer(target *MeshPeer, bondSats int) error {
	m.mu.Lock()
	if target.closed || !m.peerMappedLocked(target) || target.IdentityPK == nil {
		m.mu.Unlock()
		return errDuplicateConnection
	}
	if !m.meshCapExemptLocked(target, bondSats) && m.countNonExemptAdmittedLocked() >= m.maxPeers {
		m.mu.Unlock()
		m.refuseMeshFull(target)
		return errMeshFull
	}
	target.BondSats = bondSats
	target.bondChecked = true
	target.admitted = true
	m.mu.Unlock()
	return nil
}

func admittedPrimaryLocked(key string, peer *MeshPeer) bool {
	return peer != nil && peer.Peer != nil && peer.IdentityPK != nil &&
		peer.admitted && !peer.closed && key == fmt.Sprintf("%x", peer.IdentityPK.Compressed())
}

func (m *Manager) admittedPeer(identity string) (admittedSendPeer, bool) {
	m.mu.RLock()
	peer := m.peers[identity]
	if !admittedPrimaryLocked(identity, peer) {
		m.mu.RUnlock()
		return admittedSendPeer{}, false
	}
	target := admittedSendPeer{
		identity: identity, peer: peer.Peer, identityPK: peer.IdentityPK, transport: peer.transport,
	}
	m.mu.RUnlock()
	return target, true
}

func (m *Manager) admittedPeers(excludeIdentity string) []admittedSendPeer {
	m.mu.RLock()
	peers := make([]admittedSendPeer, 0, len(m.peers))
	for identity, peer := range m.peers {
		if identity == excludeIdentity || !admittedPrimaryLocked(identity, peer) {
			continue
		}
		peers = append(peers, admittedSendPeer{
			identity: identity, peer: peer.Peer, identityPK: peer.IdentityPK, transport: peer.transport,
		})
	}
	m.mu.RUnlock()
	return peers
}
