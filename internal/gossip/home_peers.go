package gossip

import (
	"sort"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

var backupHomeHoldPeriod = 3 * time.Minute

type owedHomeCandidate struct {
	owner, peer string
	since       time.Time
}

func (m *Manager) initializeBackupHomePeers(store *messaging.PrivateHomeStore) {
	m.homePeerMu.Lock()
	m.homeOwed = make(map[string]map[string]time.Time)
	m.homeHeldUntil = make(map[string]time.Time)
	m.backupHomePeers = make(map[string]struct{})
	m.homePeerMu.Unlock()
	if store != nil {
		_ = store.ForEachRoutingHomeRoute(func(owner string, route messaging.PrivateHomeRoute) error {
			if containsHome(route.Homes, m.ownIdentity()) {
				m.markHomeOwed(owner, route.Homes, route.EgressFloor)
			}
			return nil
		})
	}
	if m.msgStore != nil {
		_ = m.msgStore.ForEachProtectedAcknowledgementRoute(func(owner string, route messaging.AcknowledgementRoute) error {
			if containsHome(route.Homes, m.ownIdentity()) {
				m.markHomeOwed(owner, route.Homes, route.EgressFloor)
			}
			return nil
		})
	}
	m.refreshBackupHomePeers()
}

func (m *Manager) markHomeOwed(owner string, homes []string, floor envelope.EgressFloor) {
	connected := make(map[string]struct{})
	m.mu.RLock()
	for identity, peer := range m.peers {
		if admittedPrimaryLocked(identity, peer) {
			connected[identity] = struct{}{}
		}
	}
	m.mu.RUnlock()
	now := m.backupHomeNow()
	owner = strings.ToLower(owner)
	m.homePeerMu.Lock()
	owed := m.homeOwed[owner]
	if owed == nil {
		owed = make(map[string]time.Time)
		m.homeOwed[owner] = owed
	}
	for _, peer := range homes {
		peer = strings.ToLower(peer)
		if peer == "" || peer == m.ownIdentity() {
			continue
		}
		if _, online := connected[peer]; online {
			continue
		}
		destination, _ := m.destinationForPeer(peer)
		if !allowNonEnvelopeEgress(floor, destination) {
			continue
		}
		if _, exists := owed[peer]; !exists {
			owed[peer] = now
		}
	}
	if len(owed) == 0 {
		delete(m.homeOwed, owner)
	}
	m.homePeerMu.Unlock()
	m.refreshBackupHomePeers()
}

func (m *Manager) markHomePeerOwed(owner, peer string, floor envelope.EgressFloor) {
	owner = strings.ToLower(owner)
	peer = strings.ToLower(peer)
	if owner == "" || peer == "" || peer == m.ownIdentity() {
		return
	}
	destination, _ := m.destinationForPeer(peer)
	if !allowNonEnvelopeEgress(floor, destination) {
		return
	}
	m.homePeerMu.Lock()
	owed := m.homeOwed[owner]
	if owed == nil {
		owed = make(map[string]time.Time)
		m.homeOwed[owner] = owed
	}
	if _, exists := owed[peer]; !exists {
		owed[peer] = m.backupHomeNow()
	}
	m.homePeerMu.Unlock()
	m.refreshBackupHomePeers()
}

func (m *Manager) clearHomeOwed(peer string) {
	peer = strings.ToLower(peer)
	m.mu.RLock()
	connection := m.peers[peer]
	heldConnection := connection != nil && admittedPrimaryLocked(peer, connection) && connection.exchange
	m.mu.RUnlock()
	now := m.backupHomeNow()
	m.homePeerMu.Lock()
	_, selected := m.backupHomePeers[peer]
	for owner, owed := range m.homeOwed {
		delete(owed, peer)
		if len(owed) == 0 {
			delete(m.homeOwed, owner)
		}
	}
	if selected && heldConnection {
		m.homeHeldUntil[peer] = now.Add(backupHomeHoldPeriod)
	} else {
		delete(m.backupHomePeers, peer)
	}
	m.homePeerMu.Unlock()
	m.refreshBackupHomePeers()
}

func (m *Manager) clearHomeOwnerOwed(owner, peer string) {
	owner, peer = strings.ToLower(owner), strings.ToLower(peer)
	m.homeCopyAck.mu.Lock()
	if pending := m.homeCopyAck.peers[peer]; pending != nil {
		if pending.overflow {
			m.homeCopyAck.mu.Unlock()
			return
		}
		for _, debt := range pending.items {
			if debt.owner == owner {
				m.homeCopyAck.mu.Unlock()
				return
			}
		}
	}
	m.homeCopyAck.mu.Unlock()
	m.homePeerMu.Lock()
	if owed := m.homeOwed[owner]; owed != nil {
		delete(owed, peer)
		if len(owed) == 0 {
			delete(m.homeOwed, owner)
		}
	}
	m.homePeerMu.Unlock()
	m.refreshBackupHomePeers()
}

func (m *Manager) refreshBackupHomePeers() {
	connected := make(map[string]*MeshPeer)
	m.mu.RLock()
	for identity, peer := range m.peers {
		if admittedPrimaryLocked(identity, peer) {
			connected[identity] = peer
		}
	}
	m.mu.RUnlock()
	limit := m.messagingPolicySnapshot().BackupHomePeers
	if limit < 1 {
		limit = 32
	}
	now := m.backupHomeNow()
	eligible := m.eligibleBackupHomeCandidates(now)
	m.homePeerMu.Lock()
	next := make(map[string]struct{}, limit)
	for peer, until := range m.homeHeldUntil {
		if now.Before(until) {
			next[peer] = struct{}{}
		} else {
			delete(m.homeHeldUntil, peer)
		}
	}
	byOwner := make(map[string][]owedHomeCandidate, len(m.homeOwed))
	owners := make([]string, 0, len(m.homeOwed))
	for owner, owed := range m.homeOwed {
		for peer, since := range owed {
			if _, chosen := next[peer]; chosen {
				continue
			}
			_, online := connected[peer]
			_, retained := m.backupHomePeers[peer]
			if online && !retained {
				continue
			}
			if !online {
				if _, canDial := eligible[peer]; !canDial {
					continue
				}
			}
			byOwner[owner] = append(byOwner[owner], owedHomeCandidate{owner: owner, peer: peer, since: since})
		}
		if len(byOwner[owner]) > 0 {
			owners = append(owners, owner)
			sort.Slice(byOwner[owner], func(i, j int) bool { return byOwner[owner][i].since.Before(byOwner[owner][j].since) })
		}
	}
	sort.Slice(owners, func(i, j int) bool {
		first, second := byOwner[owners[i]][0], byOwner[owners[j]][0]
		if first.since.Equal(second.since) {
			return owners[i] < owners[j]
		}
		return first.since.Before(second.since)
	})
	for round := 0; len(next) < limit; round++ {
		added := false
		for _, owner := range owners {
			if round >= len(byOwner[owner]) {
				continue
			}
			next[byOwner[owner][round].peer] = struct{}{}
			added = true
			if len(next) == limit {
				break
			}
		}
		if !added {
			break
		}
	}
	var release []*MeshPeer
	for peer := range m.backupHomePeers {
		if _, retained := next[peer]; retained {
			continue
		}
		if connection := connected[peer]; connection != nil && connection.exchange && m.homePeerIsOwedLocked(peer) {
			release = append(release, connection)
		}
	}
	m.backupHomePeers = next
	m.homePeerMu.Unlock()
	for _, peer := range release {
		m.removeMeshPeerWithReason(peer, "backup_home_rotation")
	}
}

func (m *Manager) eligibleBackupHomeCandidates(now time.Time) map[string]struct{} {
	eligible := make(map[string]struct{})
	if m.pex == nil || !m.pex.enabled {
		return eligible
	}
	m.pex.mu.Lock()
	defer m.pex.mu.Unlock()
	for identity, candidate := range m.pex.candidates {
		if candidate.URL == "" {
			continue
		}
		if candidate.Dialing || freshPeerAdvert(candidate.AdvertisedAt, now) && !now.Before(candidate.NextTry) {
			eligible[identity] = struct{}{}
		}
	}
	return eligible
}

func (m *Manager) homePeerIsOwedLocked(peer string) bool {
	for _, owed := range m.homeOwed {
		if _, ok := owed[peer]; ok {
			return true
		}
	}
	return false
}

func (m *Manager) releaseExpiredBackupHomePeers(now time.Time) {
	var expired []string
	m.homePeerMu.Lock()
	for peer, until := range m.homeHeldUntil {
		if !now.Before(until) {
			expired = append(expired, peer)
			delete(m.homeHeldUntil, peer)
			delete(m.backupHomePeers, peer)
		}
	}
	m.homePeerMu.Unlock()
	for _, identity := range expired {
		m.mu.RLock()
		peer := m.peers[identity]
		m.mu.RUnlock()
		if peer != nil && peer.exchange {
			m.removeMeshPeerWithReason(peer, "backup_home_rotation")
		}
	}
}

func (m *Manager) backupHomeNow() time.Time {
	if m.homePeerNow != nil {
		return m.homePeerNow()
	}
	return time.Now()
}

func (m *Manager) backupHomePeerSnapshot() map[string]struct{} {
	m.homePeerMu.RLock()
	defer m.homePeerMu.RUnlock()
	out := make(map[string]struct{}, len(m.backupHomePeers))
	for identity := range m.backupHomePeers {
		out[identity] = struct{}{}
	}
	return out
}

func (m *Manager) isBackupHomePeer(identity string) bool {
	m.homePeerMu.RLock()
	defer m.homePeerMu.RUnlock()
	_, ok := m.backupHomePeers[strings.ToLower(identity)]
	return ok
}

// BackupHomeStatuses reports connectivity only for the supplied owner's
// co-homes. It never exposes any other peer identity.
func (m *Manager) BackupHomeStatuses(homes []string) map[string]string {
	statuses := make(map[string]string, len(homes))
	for _, home := range homes {
		home = strings.ToLower(home)
		if home == "" || home == m.ownIdentity() {
			continue
		}
		status := "waiting"
		if _, connected := m.targetForIdentity(home); connected {
			status = "connected"
		}
		statuses[home] = status
	}
	return statuses
}
