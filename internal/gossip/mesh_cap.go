package gossip

// This file bounds authenticated mesh connections. v3.6.2 added a per-
// connection write queue and a node-wide send budget (transport_budget.go),
// which stop one slow or hostile peer from stalling delivery to the rest of
// the mesh — but both bound only the write side. In open mode (no [mesh]
// allowed_peers), N freshly authenticated identities still cost this node N
// goroutines, N sockets, and up to N*preAuthMaxFrameBytes of receive buffer
// before raiseFrameLimitIfAuthorized lifts the cap further, with no ceiling
// on N. maxPeers bounds that.
//
// defaultMaxPeers is sized for the fleet this matters most to: small,
// operator-run $5-10/mo boxes that need to stay up as the mesh scales past
// 50 nodes (see feedback_scale_lens). 64 authenticated peers is generous
// headroom above any legitimate mesh size today, while still bounding the
// worst case — each peer's transport queue budget (transport_budget.go) is
// capped independently of this count — to a small, fixed multiple of one
// connection's resource cost rather than "unbounded."
const defaultMaxPeers = 64

// reasonMeshFull is the close reason recorded (MeshPeer.closeReason, and
// so the connection log — see disconnectEventForPeer) when a peer is
// refused solely because the mesh is at maxPeers. It never reaches the
// peer over the wire — closeReason is local bookkeeping on each side,
// like every other admission-refusal reason — but it does make this
// refusal distinguishable from a duplicate/bond/allowlist refusal in this
// node's own log and in /mesh/status.
const reasonMeshFull = "mesh_full"

// meshCapExemptLocked reports whether peer is exempt from maxPeers: a
// configured seed, any peer at all once [mesh] allowed_peers is enabled
// (every peer that reaches admission under an enabled allowlist is, by
// construction, one of its named entries — checkAllowedPeer/allowPeerExact
// already refused anyone else before this point), or a peer whose bond was
// required and verified positive. bondSats is the balance about to be
// recorded for this admission (or the peer's own BondSats, for an
// already-admitted peer); it is passed in rather than read off peer because
// admitPeer evaluates this before that field is set. Requires m.mu held
// (read or write).
func (m *Manager) meshCapExemptLocked(peer *MeshPeer, bondSats int) bool {
	if peer.seed {
		return true
	}
	if m.isClassPeer(peerIdentity(peer)) {
		return true
	}
	if m.allowlist.enabled() {
		return true
	}
	if m.isBackupHomePeer(peerIdentity(peer)) {
		return true
	}
	if m.bondChecker != nil && m.bondChecker.Required() && bondSats > 0 {
		return true
	}
	identity := peerIdentity(peer)
	return identity != "" && m.pex.isSeedIdentity(identity)
}

// countNonExemptAdmittedLocked counts currently admitted peers that count
// toward maxPeers — the same set meshCapExemptLocked would let through.
// Requires m.mu held (read or write).
func (m *Manager) countNonExemptAdmittedLocked() int {
	n := 0
	for identity, peer := range m.peers {
		if !admittedPrimaryLocked(identity, peer) {
			continue
		}
		if m.meshCapExemptLocked(peer, peer.BondSats) {
			continue
		}
		n++
	}
	return n
}

// incrCapRefusal bumps the cumulative mesh-full refusal counter (lock-free).
func (m *Manager) incrCapRefusal() { m.capRefusals.Add(1) }

// PeerCapStatus reports the live state of the maxPeers bound for
// /mesh/status: the configured cap, how many currently admitted peers count
// against it (exempt peers are excluded, matching the cap's own
// accounting), and how many admissions have been refused for being over it
// since this node started.
type PeerCapStatus struct {
	Max      int   `json:"max"`
	Count    int   `json:"count"`
	Refusals int64 `json:"refusals"`
}

// PeerCapStatus returns a snapshot of the current maxPeers bound.
func (m *Manager) PeerCapStatus() PeerCapStatus {
	m.mu.RLock()
	count := m.countNonExemptAdmittedLocked()
	max := m.maxPeers
	m.mu.RUnlock()
	return PeerCapStatus{Max: max, Count: count, Refusals: m.capRefusals.Load()}
}

// refuseMeshFull logs and counts a cap refusal, then closes target with
// reasonMeshFull. Called by admitPeer after releasing m.mu — never while
// holding it, matching every other admission-refusal path in this package
// (checkAllowedPeer, the bond checks in establishAndAuthorizePeer and
// handlePeerMessage) and the rule against sending or closing while the
// manager's peer lock is held.
func (m *Manager) refuseMeshFull(target *MeshPeer) {
	m.incrCapRefusal()
	m.logger.Warn("mesh peer refused: at max_peers cap",
		"inbound", target.Direction == "inbound", "max_peers", m.maxPeers)
	m.removeMeshPeerWithReason(target, reasonMeshFull)
}
