package gossip

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/auth"
)

// The mesh network gate. Every node sends its interest frame (MsgTopics)
// first on a new connection, in both directions (manager_connect.go). A
// testnet node puts "network":"testnet" in it; a mainnet node sends no
// network field, so its frame is byte for byte what it was, and a peer that
// sends none is mainnet. A peer whose interest frame names another network,
// or a network this build does not know, is refused: the frame is not
// processed and every socket of that identity is closed. Until a testnet
// node has its peer's interest frame, it processes nothing else from that
// peer, so no envelope, SHIP sync or other frame crosses before the network
// is known. A mainnet node keeps processing frames as before; a testnet peer
// it meets is refused at that peer's interest frame, which comes first.
//
// The same holds for what a testnet node sends. After the handshake it sends
// only its own interest frame; the SHIP set, the private-home records and the
// catch-up requests are held (holdConnectSends) until the peer's interest
// frame has passed the gate with the same network, and every later
// application send to a peer whose network is not yet known is refused
// (sendApplication). A peer that sends no network, or the other one, is
// refused at its interest frame and is never sent any of them. A mainnet node
// sends exactly as before.
//
// A testnet peer that is admitted but never sends its interest frame does not
// hold its mesh slot for good: networkProofTimeout after the connect-time sends
// were held, the node closes it (reason network_proof_timeout). Mainnet has no
// such deadline.

// networkProofTimeout is how long a testnet node waits for an admitted peer's
// interest frame, the proof of its network, before it closes the peer. It is a
// fixed bound, not a config key: an honest node sends the frame in its first
// frames after the handshake.
const networkProofTimeout = 60 * time.Second

// networkProofReason is the fixed close reason, and log text, of that deadline.
const networkProofReason = "network_proof_timeout"

// errPeerNetworkMismatch is the fixed refusal of a peer on another network.
var errPeerNetworkMismatch = errors.New("mesh peer runs on another BSV network")

// errPeerNetworkUnknown is the fixed refusal of a testnet send to a peer whose
// interest frame has not yet shown its network.
var errPeerNetworkUnknown = errors.New("mesh peer network not yet known")

func normalizeNetwork(n chainnet.Network) chainnet.Network {
	if n == chainnet.Testnet {
		return chainnet.Testnet
	}
	return chainnet.Mainnet
}

// announcedNetwork is the network field of this node's interest frame:
// empty on mainnet.
func (m *Manager) announcedNetwork() string {
	if m.network == chainnet.Testnet {
		return string(chainnet.Testnet)
	}
	return ""
}

// gatePeerNetwork applies the gate to one decoded frame from an admitted
// peer. It returns errPeerNetworkMismatch, after closing the peer, for an
// interest frame from another network, and drop for a frame a testnet node
// receives before that peer's interest frame.
func (m *Manager) gatePeerNetwork(sender string, msg *Message) (drop bool, err error) {
	if msg.Type == MsgTopics {
		var tp struct {
			Network string `json:"network"`
		}
		_ = json.Unmarshal(msg.Data, &tp) // onTopics handles a malformed frame
		peer, parseErr := chainnet.Parse(tp.Network)
		if parseErr != nil || peer != m.network {
			m.logger.Warn("mesh peer refused: it runs on another BSV network", "peer", truncate(sender))
			m.removePeerWithReason(sender, "network_mismatch")
			return false, errPeerNetworkMismatch
		}
		return false, nil
	}
	if m.network != chainnet.Testnet {
		return false, nil
	}
	m.mu.RLock()
	_, announced := m.interests[sender]
	m.mu.RUnlock()
	return !announced, nil
}

// peerNetworkKnown reports whether a send to the peer may go out: always on
// mainnet, and on testnet once the peer's interest frame has passed the gate.
func (m *Manager) peerNetworkKnown(identity string) bool {
	if m.network != chainnet.Testnet {
		return true
	}
	m.mu.RLock()
	_, announced := m.interests[identity]
	m.mu.RUnlock()
	return announced
}

// announceInterestsFor sends the interest frame and, on mainnet, starts the
// private-home catch-up as before. On testnet it sends only the frame; the
// rest waits in holdConnectSends.
func (m *Manager) announceInterestsFor(peer *auth.Peer, identity string) error {
	if m.network == chainnet.Testnet {
		return m.sendInterestAnnouncement(peer, identity)
	}
	return m.announceInterests(peer, identity)
}

// holdConnectSends holds, on a testnet node, the connect-time sends (private
// homes, the SHIP set, catch-up requests) until the peer's interest frame has
// passed the gate, and reports true. If that frame has already passed, it
// sends them now. On mainnet it does nothing and reports false, and the
// caller sends as it always did.
func (m *Manager) holdConnectSends(mp *MeshPeer, peer *auth.Peer, identity string) bool {
	if m.network != chainnet.Testnet || m.skipConnectHold {
		return false
	}
	send := func() {
		m.startPrivateHomeAnnounce(peer, identity)
		if !m.hasPeerConnection(mp) {
			return
		}
		m.announceSHIP(peer, identity)
		if !m.hasPeerConnection(mp) {
			return
		}
		m.requestCatchUp(peer, identity)
	}
	m.mu.Lock()
	_, announced := m.interests[identity]
	if !announced && !mp.closed {
		mp.heldConnectSends = send
		wait := networkProofTimeout
		if m.networkProofWait > 0 {
			wait = m.networkProofWait
		}
		mp.proofTimer = time.AfterFunc(wait, func() { m.expireNetworkProof(mp, identity) })
	}
	m.mu.Unlock()
	if announced {
		send()
	}
	return true
}

// releaseConnectSends runs the sends held for the peer once its interest frame
// has been recorded. It runs them at most once.
func (m *Manager) releaseConnectSends(identity string) {
	m.mu.Lock()
	mp := m.peers[identity]
	var send func()
	if _, announced := m.interests[identity]; announced && mp != nil {
		send, mp.heldConnectSends = mp.heldConnectSends, nil
		stopProofTimerLocked(mp)
	}
	m.mu.Unlock()
	if send != nil {
		send()
	}
}

// stopProofTimerLocked stops mp's network-proof deadline. The caller holds m.mu.
func stopProofTimerLocked(mp *MeshPeer) {
	if mp.proofTimer != nil {
		mp.proofTimer.Stop()
		mp.proofTimer = nil
	}
}

// releaseHeldSends drops a closed peer's held connect-time sends and stops its
// network-proof deadline, so neither outlives the connection.
func (m *Manager) releaseHeldSends(mp *MeshPeer) {
	m.mu.Lock()
	mp.heldConnectSends = nil
	stopProofTimerLocked(mp)
	m.mu.Unlock()
}

// expireNetworkProof closes a testnet peer that is still held, still without
// an interest frame, when its deadline passes. The check and the claim of the
// held sends share one lock: a release that runs after it finds nothing to
// send, so a peer whose interest frame lands between the check and the close
// is closed, as at the deadline, without its held sends running.
func (m *Manager) expireNetworkProof(mp *MeshPeer, identity string) {
	m.mu.Lock()
	_, announced := m.interests[identity]
	pending := !mp.closed && !announced && mp.heldConnectSends != nil
	if pending {
		mp.heldConnectSends = nil
		stopProofTimerLocked(mp)
	}
	m.mu.Unlock()
	if !pending {
		return
	}
	if m.afterProofCheck != nil {
		m.afterProofCheck()
	}
	m.logger.Warn("mesh peer closed: it did not prove its BSV network in time", "peer", truncate(identity), "reason", networkProofReason)
	m.removeMeshPeerWithReason(mp, networkProofReason)
}
