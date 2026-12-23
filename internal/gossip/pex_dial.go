package gossip

import (
	"context"
	"errors"
	"math/rand"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

var (
	peerExchangeDialInterval = 30 * time.Second
	peerExchangeBackoffBase  = time.Minute
	peerExchangeBackoffMax   = time.Hour
	peerExchangeMismatchWait = 6 * time.Hour
)

// RunPeerExchange maintains bounded connections learned from authenticated
// heartbeat advertisements. Configured seeds are excluded from this loop.
func (m *Manager) RunPeerExchange(ctx context.Context) {
	if m.pex == nil || !m.pex.enabled {
		return
	}
	ticker := time.NewTicker(peerExchangeDialInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			for _, candidate := range m.exchangeCandidates(now) {
				go m.dialExchangeCandidate(ctx, candidate)
			}
		}
	}
}

func (m *Manager) exchangeCandidates(now time.Time) []*peerCandidate {
	if store := m.messagingPolicySnapshot().PrivateHomes; store != nil {
		// Record-change callbacks run under the registry writer lock. Refresh here,
		// outside that callback, so retained peers stay current without a detached
		// goroutine that can outlive a test or a shutting-down message store.
		m.releaseExpiredBackupHomePeers(now)
		m.refreshBackupHomePeers()
	}
	connected := make(map[string]struct{})
	liveExchange := 0
	nonExemptAdmitted := 0
	m.mu.RLock()
	for identity, peer := range m.peers {
		if peer.admitted && peer.IdentityPK != nil {
			connected[peerIdentity(peer)] = struct{}{}
		}
		if admittedPrimaryLocked(identity, peer) {
			if peer.exchange {
				liveExchange++
			}
			if !m.meshCapExemptLocked(peer, peer.BondSats) {
				nonExemptAdmitted++
			}
		}
	}
	m.mu.RUnlock()
	unlisted := m.unlistedIdentitySnapshot()
	backupHomes := m.backupHomePeerSnapshot()

	m.pex.mu.Lock()
	defer m.pex.mu.Unlock()
	inFlight := 0
	for _, candidate := range m.pex.candidates {
		if candidate.Dialing {
			inFlight++
		}
	}
	available := m.pex.maxPeers - liveExchange - inFlight
	// Peer exchange has its own, smaller sub-cap (max_exchange_peers), but
	// must not push the node past the overall max_peers cap either — see
	// mesh_cap.go. This is a best-effort pre-filter to avoid a wasted dial;
	// admitPeer is the authoritative, race-free enforcement regardless.
	if capRoom := m.maxPeers - nonExemptAdmitted; capRoom < available {
		available = capRoom
	}
	backupEligible := make([]*peerCandidate, 0, len(backupHomes))
	ordinaryEligible := make([]*peerCandidate, 0, len(m.pex.candidates))
	for _, candidate := range m.pex.candidates {
		_, hidden := unlisted[normalizeIdentity(candidate.Identity)]
		if candidate.Dialing || hidden || !freshPeerAdvert(candidate.AdvertisedAt, now) || now.Before(candidate.NextTry) {
			continue
		}
		if candidate.Identity == m.localIdentity || !m.allowlist.allows(candidate.Identity) {
			continue
		}
		if _, ok := connected[candidate.Identity]; ok {
			continue
		}
		if _, seed := m.pex.seedURLs[candidate.URL]; seed {
			continue
		}
		if _, configuredSeed := m.pex.seedIDs[candidate.Identity]; configuredSeed {
			continue
		}
		if _, retained := backupHomes[candidate.Identity]; retained &&
			m.allowNonEnvelopePeerSend(candidate.Identity, sendHomeRecord, envelope.EgressPublicOK) {
			backupEligible = append(backupEligible, candidate)
		} else {
			ordinaryEligible = append(ordinaryEligible, candidate)
		}
	}
	rand.Shuffle(len(backupEligible), func(i, j int) { backupEligible[i], backupEligible[j] = backupEligible[j], backupEligible[i] })
	rand.Shuffle(len(ordinaryEligible), func(i, j int) { ordinaryEligible[i], ordinaryEligible[j] = ordinaryEligible[j], ordinaryEligible[i] })
	selected := make([]*peerCandidate, 0, 2)
	for _, candidate := range backupEligible {
		if len(selected) == 2 {
			break
		}
		candidate.Dialing = true
		copyCandidate := *candidate
		selected = append(selected, &copyCandidate)
	}
	ordinaryLimit := min(max(available, 0), 2-len(selected), len(ordinaryEligible))
	for _, candidate := range ordinaryEligible[:ordinaryLimit] {
		candidate.Dialing = true
		copyCandidate := *candidate
		selected = append(selected, &copyCandidate)
	}
	return selected
}

func (m *Manager) dialExchangeCandidate(ctx context.Context, candidate *peerCandidate) {
	if m.peerUnlisted(candidate.Identity) {
		m.noteExchangeFailure(candidate.Identity, false)
		return
	}
	closedMode := m.allowlist != nil && m.allowlist.enabled()
	mp, transport, _, err := m.connectPeer(ctx, candidate.URL, connectPeerOptions{
		expectedIdentity: candidate.Identity,
		exchange:         true,
		guardPrivate:     !closedMode,
		dialTimeout:      10 * time.Second,
	})
	if err != nil {
		m.noteExchangeFailure(candidate.Identity, errors.Is(err, errIdentityMismatch))
		return
	}
	m.noteExchangeSuccess(candidate.Identity)
	// Record the back-off before the connection leaves the peer table. The
	// candidate is skipped while connected; once removed with its back-off
	// still unset (as it was when this ran after the removal), a dial round
	// landing in between found it dialable and redialed a peer that had just
	// closed on it, such as one at its mesh cap.
	var reason string
	select {
	case <-ctx.Done():
		reason = "context_cancelled"
	case <-transport.Done():
		reason = transport.CloseReason()
		if reason == "" {
			reason = "transport_closed"
		}
	}
	m.pex.mu.Lock()
	if current := m.pex.candidates[candidate.Identity]; current != nil {
		current.Dialing = false
		current.NextTry = time.Now().Add(peerExchangeBackoffBase)
	}
	m.pex.mu.Unlock()
	m.removeMeshPeerWithReason(mp, reason)
}

func (m *Manager) noteExchangeSuccess(identity string) {
	m.pex.mu.Lock()
	if candidate := m.pex.candidates[identity]; candidate != nil {
		candidate.Dialing = false
		candidate.Failures = 0
		candidate.NextTry = time.Time{}
	}
	m.pex.mu.Unlock()
}

func (m *Manager) noteExchangeFailure(identity string, mismatch bool) {
	now := time.Now()
	m.pex.mu.Lock()
	candidate := m.pex.candidates[identity]
	if candidate == nil {
		m.pex.mu.Unlock()
		m.refreshBackupHomePeers()
		return
	}
	candidate.Dialing = false
	if mismatch {
		candidate.NextTry = now.Add(peerExchangeMismatchWait)
		m.pex.mu.Unlock()
		m.refreshBackupHomePeers()
		return
	}
	candidate.Failures++
	delay := peerExchangeBackoffBase * time.Duration(uint64(1)<<min(candidate.Failures-1, 10))
	if delay > peerExchangeBackoffMax {
		delay = peerExchangeBackoffMax
	}
	candidate.NextTry = now.Add(delay)
	m.pex.mu.Unlock()
	m.refreshBackupHomePeers()
}
