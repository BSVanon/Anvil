package gossip

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
	"github.com/BSVanon/Anvil/internal/netguard"
)

const maxRefusalBackoff = 10 * time.Minute

// seedRecheckIntervals is how many seed intervals pass between two re-dials of
// a seed URL while its proven identity is connected only through a socket this
// node did not dial. A proof outlives the seed URL changing hands only that
// long. Ten keeps the cost to one handshake per ten intervals (five minutes
// at the node's 30-second seed interval), which ends as a duplicate, while a
// seed whose URL now answers with another key stops naming the old one within
// five minutes. A shorter count would redial every few ticks and restart the
// churn the in-either-direction rule below prevents.
const seedRecheckIntervals = 10

// ConnectSeedWithReconnect maintains one configured seed. Once the endpoint's
// identity is known, a connection for that identity in either direction
// suppresses redials. This prevents reciprocal seed entries from churning.
// While the identity is connected only through a socket this node did not
// dial, the seed is dialed again every seedRecheckIntervals intervals: the dial
// ends as a duplicate and refreshes the proof, proves another identity and
// replaces it, or fails and drops it.
func (m *Manager) ConnectSeedWithReconnect(ctx context.Context, endpoint string, interval time.Duration) {
	consecutiveFails := 0
	consecutiveRefusals := 0
	knownIdentity := ""
	forceEndpointRedial := false
	inboundOnlyTicks := 0
	for {
		if forceEndpointRedial && m.identitySupportsExactRemoval(knownIdentity) {
			forceEndpointRedial = false
		}
		if !forceEndpointRedial && knownIdentity != "" && m.hasIdentityConnection(knownIdentity) &&
			!m.seedRecheckDue(knownIdentity, &inboundOnlyTicks) {
			if !waitSeedInterval(ctx, interval) {
				return
			}
			continue
		}
		inboundOnlyTicks = 0
		forceEndpointRedial = false

		mp, transport, identity, err := m.connectPeer(ctx, endpoint, connectPeerOptions{seed: true, dialTimeout: 10 * time.Second})
		if identity != "" {
			knownIdentity = identity
			m.noteSeedIdentity(identity)
		}
		m.noteSeedDial(endpoint, identity, err == nil || errors.Is(err, errDuplicateConnection))
		if err != nil {
			switch {
			case errors.Is(err, errSelfConnection):
				m.logger.Warn("[mesh] seeds entry is this node itself; not dialing it again", "endpoint", logaddr.Value(endpoint))
				return
			case errors.Is(err, errDuplicateConnection):
				if !waitSeedInterval(ctx, interval) {
					return
				}
				continue
			case errors.Is(err, errPeerRefused):
				consecutiveRefusals++
				delay := interval * time.Duration(uint64(1)<<min(consecutiveRefusals, 5))
				if delay > maxRefusalBackoff {
					delay = maxRefusalBackoff
				}
				m.logger.Warn("seed peer refused by allowed_peers, backing off",
					"endpoint", logaddr.Value(endpoint), "peer", truncate(identity), "retry_in", delay)
				if !waitSeedInterval(ctx, delay) {
					return
				}
				continue
			default:
				consecutiveFails++
				delay := interval * time.Duration(uint64(1)<<min(consecutiveFails-1, 4))
				if delay > 5*time.Minute {
					delay = 5 * time.Minute
				}
				m.logger.Warn("seed peer connect failed, retrying", "error_class", netguard.ErrorClass(err), "retry_in", delay, "consecutive_fails", consecutiveFails)
				if !waitSeedInterval(ctx, delay) {
					return
				}
				continue
			}
		}

		consecutiveFails = 0
		consecutiveRefusals = 0
		m.logger.Info("seed peer connected", "endpoint", logaddr.Value(endpoint), "peer", truncate(identity))
		select {
		case <-transport.Done():
			reason := transport.CloseReason()
			if reason == "" {
				reason = "transport_closed"
			}
			m.removeMeshPeerWithReason(mp, reason)
			forceEndpointRedial = m.needsCompatibilityRedial(mp, knownIdentity)
			m.logger.Warn("seed peer disconnected, reconnecting", "endpoint", logaddr.Value(endpoint), "retry_in", interval)
		case <-ctx.Done():
			m.removeMeshPeerWithReason(mp, "context_cancelled")
			return
		}
		if !waitSeedInterval(ctx, interval) {
			return
		}
	}
}

// ConnectClassPeerWithReconnect maintains an identity-pinned receive-only
// peer URL with the same reconnect behavior as a configured seed.
func (m *Manager) ConnectClassPeerWithReconnect(ctx context.Context, identity, endpoint string, interval time.Duration) {
	for {
		if m.hasIdentityConnection(identity) {
			if !waitSeedInterval(ctx, interval) {
				return
			}
			continue
		}
		mp, transport, _, err := m.connectPeer(ctx, endpoint, connectPeerOptions{
			expectedIdentity: identity,
			dialTimeout:      10 * time.Second,
		})
		if err != nil {
			if errors.Is(err, errSelfConnection) || errors.Is(err, errIdentityMismatch) {
				m.logger.Warn("class peer configuration refused", "self_connection", errors.Is(err, errSelfConnection))
				return
			}
			if !waitSeedInterval(ctx, interval) {
				return
			}
			continue
		}
		select {
		case <-transport.Done():
			reason := transport.CloseReason()
			if reason == "" {
				reason = "transport_closed"
			}
			m.removeMeshPeerWithReason(mp, reason)
		case <-ctx.Done():
			m.removeMeshPeerWithReason(mp, "context_cancelled")
			return
		}
		if !waitSeedInterval(ctx, interval) {
			return
		}
	}
}

// seedRecheckDue counts one seed interval while identity is connected only
// through a socket this node did not dial, and reports whether the seed URL is
// due for another dial. A socket this node dialed resets the count: its dial is
// the live proof.
func (m *Manager) seedRecheckDue(identity string, ticks *int) bool {
	m.mu.RLock()
	peer := m.peers[identity]
	inboundOnly := peer != nil && peer.Direction != "outbound"
	m.mu.RUnlock()
	if !inboundOnly {
		*ticks = 0
		return false
	}
	*ticks++
	return *ticks >= seedRecheckIntervals
}

func (m *Manager) identitySupportsExactRemoval(identity string) bool {
	m.mu.RLock()
	_, ok := m.duplicateSafePeers[identity]
	m.mu.RUnlock()
	return ok
}

func (m *Manager) needsCompatibilityRedial(peer *MeshPeer, identity string) bool {
	if peer == nil || identity == "" {
		return false
	}
	m.mu.RLock()
	reason := peer.closeReason
	_, exactRemoval := m.duplicateSafePeers[identity]
	m.mu.RUnlock()
	return !exactRemoval && reason != "duplicate_connection" &&
		reason != "self_connection" && reason != "identity_mismatch"
}

func waitSeedInterval(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Stop gracefully disconnects all peers, closing their transport connections.
func (m *Manager) Stop() {
	m.stopOnce.Do(func() {
		m.lifecycleCancel()
		m.cancelAllHomeCatchUp()
		m.stopHomeCopyRetries()
		m.mu.Lock()
		unique := make(map[*MeshPeer]struct{}, len(m.peers))
		peers := make([]*MeshPeer, 0, len(m.peers))
		for _, peer := range m.peers {
			if _, seen := unique[peer]; seen {
				continue
			}
			unique[peer] = struct{}{}
			peer.closed = true
			peer.closeReason = "shutdown"
			m.watch.noteGone(peerIdentity(peer)) // the same record every other detach makes
			peers = append(peers, peer)
		}
		m.peers = make(map[string]*MeshPeer)
		m.census.peerTags = make(map[string]string)
		m.mu.Unlock()
		for _, peer := range peers {
			m.closeDetachedPeer(peer, "shutdown", 0)
		}
		m.homeWorkerWG.Wait()
		m.census.wg.Wait()
	})
}

// allowPeerMessage checks the per-identity gossip token bucket.
func (m *Manager) allowPeerMessage(peerPK string) bool {
	m.peerRateMu.Lock()
	defer m.peerRateMu.Unlock()
	now := time.Now()
	pr, ok := m.peerRates[peerPK]
	if !ok {
		m.peerRates[peerPK] = &peerRate{tokens: float64(m.rateBurst) - 1, lastSeen: now}
		return true
	}
	pr.tokens += now.Sub(pr.lastSeen).Seconds() * m.ratePerSec
	if pr.tokens > float64(m.rateBurst) {
		pr.tokens = float64(m.rateBurst)
	}
	pr.lastSeen = now
	if pr.tokens < 1 {
		pr.dropCount++
		if pr.dropCount >= 200 && now.Sub(pr.lastWarnAt) > 10*time.Minute {
			pr.dropCount = 0
			pr.lastWarnAt = now
			m.peerRateMu.Unlock()
			m.logger.Warn("gossip spam detected, sending warning", "peer", truncate(peerPK), "drops", 200)
			m.broadcastSlashWarning(peerPK, SlashGossipSpam, "sustained rate limit violation (200+ drops)")
			m.peerRateMu.Lock()
		}
		return false
	}
	pr.tokens--
	return true
}

// refundPeerMessage gives back the one token allowPeerMessage took for an
// envelope this node's own store refused. It only adds tokens, capped at the
// burst, to at most burst refunds per peer per rolling minute, and touches no
// drop, warning or timing state.
func (m *Manager) refundPeerMessage(peerPK string) {
	m.peerRateMu.Lock()
	defer m.peerRateMu.Unlock()
	if pr, ok := m.peerRates[peerPK]; ok && pr.allow(time.Now(), m.rateBurst) {
		pr.tokens = math.Min(pr.tokens+1, float64(m.rateBurst))
	}
}

func truncate(s string) string {
	if len(s) > 16 {
		return s[:16] + "..."
	}
	return s
}
