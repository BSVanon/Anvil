package gossip

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

const (
	maxKnownUnlisted = 4096
	knownUnlistedTTL = 12 * time.Hour // exceeds the six-hour SHIP record TTL
)

type knownUnlistedEntry struct {
	identity  string
	learnedAt time.Time
}

// Unlisted reports whether this node suppresses public mesh discovery.
func (m *Manager) Unlisted() bool { return m != nil && m.unlisted }

func (m *Manager) peerUnlisted(identity string) bool {
	identity = normalizeIdentity(identity)
	if m == nil || identity == "" {
		return false
	}
	m.mu.RLock()
	peer := m.peers[identity]
	live := peer != nil && !peer.closed && peer.unlisted
	m.mu.RUnlock()
	return live || m.knownUnlistedIdentity(identity)
}

func (m *Manager) setPeerUnlisted(identity string, unlisted bool) {
	identity = normalizeIdentity(identity)
	wasRetained := m.knownUnlistedIdentity(identity)
	if unlisted {
		m.presenceMu.Lock()
		defer m.presenceMu.Unlock()
	}
	m.mu.Lock()
	becameUnlisted := unlisted && !wasRetained
	if peer := m.peers[identity]; peer != nil {
		becameUnlisted = !peer.unlisted && unlisted
		peer.unlisted = unlisted
	}
	m.mu.Unlock()
	// Publish the retained bit before purging while presence writers are
	// excluded. A concurrent presence operation therefore completes while the
	// identity is still listed, or observes the bit and refuses the record.
	m.updateKnownUnlisted(identity, unlisted, m.unlistedTime())
	if becameUnlisted {
		m.purgeUnlistedPresence(identity)
	}
}

// PeerIsUnlisted reports the retained privacy bit learned only from that
// authenticated peer's own interest announcement.
func (m *Manager) PeerIsUnlisted(identity string) bool { return m.peerUnlisted(identity) }

func (m *Manager) refusesPresenceEnvelope(env *envelope.Envelope) bool {
	return env != nil && env.Topic == "mesh:heartbeat" && m.PeerIsUnlisted(env.Pubkey)
}

// PublicEnvelopeAllowed is the single unauthenticated-read predicate for
// heartbeat presence. Every other envelope topic remains ordinary relayed
// data, regardless of its signer.
func (m *Manager) PublicEnvelopeAllowed(env *envelope.Envelope, origins ...envelope.Origin) bool {
	if env == nil {
		return false
	}
	if env.Topic != "mesh:heartbeat" {
		return true
	}
	if m == nil {
		return true
	}
	protected := len(origins) > 0 && origins[0].Floor != envelope.EgressPublicOK
	if normalizeIdentity(env.Pubkey) == normalizeIdentity(m.localIdentity) {
		return (!protected && !m.localServiceHeartbeatRestricted(env)) || !env.HeartbeatHasServices()
	}
	if protected {
		return false
	}
	return m.PublicPeerView().AllowsIdentity(env.Pubkey)
}

// HeartbeatFilteringActive is the cheap read-path gate for heartbeat presence
// filtering. A wired store keeps the gate active because retained provenance
// can remain protected after a class or mode changes across a restart.
func (m *Manager) HeartbeatFilteringActive() bool {
	if m == nil {
		return false
	}
	if m.Unlisted() || m.allowlist != nil && m.allowlist.enabled() || m.classes.hasPrivateExposure() {
		return true
	}
	if m.store != nil {
		return true
	}
	m.knownUnlistedMu.Lock()
	active := len(m.knownUnlisted) != 0
	m.knownUnlistedMu.Unlock()
	return active
}

// PublicIdentityAllowed reports whether a public route may name identity.
// An unlisted local node additionally hides its explicit and connected members.
func (m *Manager) PublicIdentityAllowed(identity string) bool {
	identity = normalizeIdentity(identity)
	if m == nil || identity == "" {
		return true
	}
	if m.peerUnlisted(identity) {
		return false
	}
	if !m.Unlisted() {
		return true
	}
	if identity == normalizeIdentity(m.localIdentity) {
		return false
	}
	if m.allowlist != nil && m.allowlist.isMember(identity) {
		return false
	}
	m.mu.RLock()
	peer := m.peers[identity]
	connected := peer != nil && !peer.closed && peer.IdentityPK != nil
	m.mu.RUnlock()
	return !connected
}

func normalizeIdentity(identity string) string {
	identity = strings.ToLower(strings.TrimSpace(identity))
	if canonical, ok := canonicalIdentity(identity); ok {
		return canonical
	}
	return identity
}

func canonicalIdentity(identity string) (string, bool) {
	identity = strings.ToLower(strings.TrimSpace(identity))
	encoded, err := hex.DecodeString(identity)
	if err != nil {
		return "", false
	}
	publicKey, err := ec.ParsePubKey(encoded)
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%x", publicKey.Compressed()), true
}

func (m *Manager) unlistedTime() time.Time {
	if m != nil && m.knownUnlistedNow != nil {
		return m.knownUnlistedNow()
	}
	return time.Now()
}

func (m *Manager) updateKnownUnlisted(identity string, unlisted bool, now time.Time) {
	identity = normalizeIdentity(identity)
	if m == nil || identity == "" {
		return
	}
	active := m.liveUnlistedIdentities()
	m.knownUnlistedMu.Lock()
	defer m.knownUnlistedMu.Unlock()
	m.pruneKnownUnlistedLocked(now, active)
	for i := range m.knownUnlistedOrder {
		if m.knownUnlistedOrder[i].identity == identity {
			m.knownUnlistedOrder = append(m.knownUnlistedOrder[:i], m.knownUnlistedOrder[i+1:]...)
			break
		}
	}
	if !unlisted {
		delete(m.knownUnlisted, identity)
		return
	}
	if m.knownUnlisted == nil {
		m.knownUnlisted = make(map[string]time.Time)
	}
	for len(m.knownUnlistedOrder) >= maxKnownUnlisted {
		if !m.evictOldestDisconnectedUnlistedLocked(active) {
			break
		}
	}
	m.knownUnlisted[identity] = now
	m.knownUnlistedOrder = append(m.knownUnlistedOrder, knownUnlistedEntry{identity: identity, learnedAt: now})
}

func (m *Manager) knownUnlistedIdentity(identity string) bool {
	identity = normalizeIdentity(identity)
	if m == nil || identity == "" {
		return false
	}
	active := m.liveUnlistedIdentities()
	m.knownUnlistedMu.Lock()
	defer m.knownUnlistedMu.Unlock()
	m.pruneKnownUnlistedLocked(m.unlistedTime(), active)
	_, ok := m.knownUnlisted[identity]
	return ok
}

func (m *Manager) pruneKnownUnlistedLocked(now time.Time, active map[string]struct{}) {
	kept := m.knownUnlistedOrder[:0]
	for _, entry := range m.knownUnlistedOrder {
		_, connected := active[entry.identity]
		if !connected && now.Sub(entry.learnedAt) > knownUnlistedTTL {
			delete(m.knownUnlisted, entry.identity)
			continue
		}
		kept = append(kept, entry)
	}
	m.knownUnlistedOrder = kept
}

func (m *Manager) evictOldestDisconnectedUnlistedLocked(active map[string]struct{}) bool {
	for i, entry := range m.knownUnlistedOrder {
		if _, connected := active[entry.identity]; connected {
			continue
		}
		m.knownUnlistedOrder = append(m.knownUnlistedOrder[:i], m.knownUnlistedOrder[i+1:]...)
		delete(m.knownUnlisted, entry.identity)
		return true
	}
	return false
}

func (m *Manager) liveUnlistedIdentities() map[string]struct{} {
	active := make(map[string]struct{})
	if m == nil {
		return active
	}
	m.mu.RLock()
	for identity, peer := range m.peers {
		if peer != nil && !peer.closed && peer.unlisted {
			active[normalizeIdentity(identity)] = struct{}{}
		}
	}
	m.mu.RUnlock()
	return active
}

func (m *Manager) unlistedIdentitySnapshot() map[string]struct{} {
	identities := m.liveUnlistedIdentities()
	m.knownUnlistedMu.Lock()
	m.pruneKnownUnlistedLocked(m.unlistedTime(), identities)
	for identity := range m.knownUnlisted {
		identities[identity] = struct{}{}
	}
	m.knownUnlistedMu.Unlock()
	return identities
}

func (m *Manager) knownUnlistedCount() int {
	if m == nil {
		return 0
	}
	active := m.liveUnlistedIdentities()
	m.knownUnlistedMu.Lock()
	defer m.knownUnlistedMu.Unlock()
	m.pruneKnownUnlistedLocked(m.unlistedTime(), active)
	return len(m.knownUnlisted)
}

func (m *Manager) purgeUnlistedPresence(identity string) {
	identity = normalizeIdentity(identity)
	if m.store != nil {
		envelopes, _ := m.store.QueryExactTopicAll("mesh:heartbeat", 0)
		for _, env := range envelopes {
			if normalizeIdentity(env.Pubkey) == identity {
				_, _ = m.store.Delete(env.Topic, env.Key())
			}
		}
	}
	if m.pex != nil {
		m.pex.mu.Lock()
		for key, candidate := range m.pex.candidates {
			if normalizeIdentity(key) == identity || candidate != nil && normalizeIdentity(candidate.Identity) == identity {
				delete(m.pex.candidates, key)
			}
		}
		m.pex.mu.Unlock()
	}
	if m.overlayDir != nil {
		m.overlayDir.RemoveSHIPPeerByIdentity(identity)
		if directory, ok := m.overlayDir.(interface{ RemoveSLAPProviderByIdentity(string) }); ok {
			directory.RemoveSLAPProviderByIdentity(identity)
		}
	}
	if m.connLog != nil {
		m.connLog.HideIdentity(identity)
	}
	if m.slashTracker != nil {
		m.slashTracker.hideIdentity(identity)
	}
	m.notifyPresencePurged()
}

// HasUnlistedPeer lets public status views suppress connection-history lists
// that could otherwise re-identify an unlisted live peer.
func (m *Manager) HasUnlistedPeer() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for identity, peer := range m.peers {
		if admittedPrimaryLocked(identity, peer) && peer.unlisted {
			return true
		}
	}
	return false
}

func (m *Manager) memberSendPeers(excludeIdentity string) []admittedSendPeer {
	m.mu.RLock()
	defer m.mu.RUnlock()
	peers := make([]admittedSendPeer, 0, len(m.peers))
	for identity, peer := range m.peers {
		if identity == excludeIdentity || !admittedPrimaryLocked(identity, peer) || !m.allowlist.isMember(identity) {
			continue
		}
		peers = append(peers, admittedSendPeer{identity: identity, peer: peer.Peer, identityPK: peer.IdentityPK, transport: peer.transport})
	}
	return peers
}

// BroadcastHeartbeat sends an unlisted node's heartbeat only to explicit
// allowed_peers members. Listed nodes retain the ordinary fan-out exactly.
func (m *Manager) BroadcastHeartbeat(env *envelope.Envelope) {
	if !m.Unlisted() {
		m.BroadcastEnvelope(env)
		return
	}
	m.broadcastEnvelopeTo(env, true, sendHeartbeat)
}
