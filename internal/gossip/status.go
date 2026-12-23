package gossip

// Status and metrics exports for the gossip manager.
// Split from manager.go for file size discipline.

import (
	"fmt"
	"time"
)

// PeerInfo holds public information about a connected mesh peer.
type PeerInfo struct {
	Identity    string `json:"identity"`
	Endpoint    string `json:"endpoint"`
	BondSats    int    `json:"bond_sats,omitempty"`
	Version     string `json:"version,omitempty"`
	ConnectedAt string `json:"connected_at,omitempty"`
	UptimeSecs  int    `json:"uptime_secs,omitempty"`
	Unlisted    bool   `json:"unlisted,omitempty"`
	// Outbound is true when this node dialed the connection, so Endpoint is
	// the URL it chose. On an inbound connection Endpoint is the client's own
	// websocket Origin and proves nothing. It is not part of any API answer.
	Outbound bool `json:"-"`
}

// PeerList returns connected peers after the legacy unlisted-only filter.
// Public surfaces must use PublicPeerView so class and closed-mode policy are
// applied too.
func (m *Manager) PeerList() []PeerInfo {
	hidden := m.unlistedIdentitySnapshot()
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.peerListLocked(hidden, time.Now())
}

// PublicPeerView is the single policy-aware projection for public topology.
// PublishTopology is false when the node is closed or locally unlisted, in
// which case public routes omit their peer lists and report Count as zero.
type PublicPeerView struct {
	Peers           []PeerInfo
	Count           int
	PeerCapCount    int
	ExchangeCount   int
	PublishTopology bool

	hidden  map[string]struct{}
	classes *classPolicy
}

// AllowsIdentity reports whether a public topology route may name identity.
// Unclassified peers retain their established public treatment.
func (v PublicPeerView) AllowsIdentity(identity string) bool {
	if !v.PublishTopology {
		return false
	}
	identity = normalizeIdentity(identity)
	if identity == "" {
		return false
	}
	if _, hidden := v.hidden[identity]; hidden {
		return false
	}
	class, classed := v.classes.classFor(identity)
	return !classed || class.isPublic()
}

// PublicPeerView returns a coherent peer list and count under the operator's
// publication policy. The hidden snapshot is taken before m.mu to preserve the
// presenceMu -> m.mu lock order used by the unlisted path.
func (m *Manager) PublicPeerView() PublicPeerView {
	if m == nil {
		return PublicPeerView{}
	}
	hidden := m.unlistedIdentitySnapshot()
	view := PublicPeerView{
		PublishTopology: !m.unlisted && (m.allowlist == nil || !m.allowlist.enabled()),
		hidden:          hidden,
		classes:         m.classes,
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for identity, peer := range m.peers {
		if peer.unlisted {
			hidden[normalizeIdentity(identity)] = struct{}{}
		}
	}
	if !view.PublishTopology {
		return view
	}
	now := time.Now()
	view.Peers = make([]PeerInfo, 0, len(m.peers))
	for peerKey, peer := range m.peers {
		identity := statusPeerIdentity(peer)
		if !view.AllowsIdentity(identity) {
			continue
		}
		view.Peers = append(view.Peers, peerInfo(peer, identity, false, now))
		if admittedPrimaryLocked(peerKey, peer) {
			if peer.exchange {
				view.ExchangeCount++
			}
			if !m.meshCapExemptLocked(peer, peer.BondSats) {
				view.PeerCapCount++
			}
		}
	}
	view.Count = len(view.Peers)
	return view
}

// OperatorPeerList returns every connected peer, including identities hidden
// from public mesh surfaces, and marks those hidden entries. Take the hidden
// identity snapshot before m.mu: unlistedIdentitySnapshot uses presenceMu and
// this ordering must never be inverted or re-enter m.mu's RLock.
func (m *Manager) OperatorPeerList() []PeerInfo {
	hidden := m.unlistedIdentitySnapshot()
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.peerListViewLocked(hidden, time.Now(), true)
}

// DialedPeers returns the connections this node dialed itself, each with the
// identity BRC-31 proved on it and the URL it dialed. It is for the node's own
// trust decisions, never a public or admin answer: a connection the peer opened
// is left out, since its endpoint is the client's own Origin. A configured seed
// whose own dial proved an identity that is connected (even through the socket
// the peer opened) is listed too.
func (m *Manager) DialedPeers() []PeerInfo {
	if m == nil {
		return nil
	}
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var list []PeerInfo
	connected := make(map[string]struct{}, len(m.peers))
	for _, p := range m.peers {
		identity := statusPeerIdentity(p)
		if identity == "" {
			continue
		}
		connected[identity] = struct{}{}
		if p.Direction == "outbound" {
			list = append(list, peerInfo(p, identity, false, now))
		}
	}
	// A configured seed this node dialed and BRC-31 proved is counted as dialed
	// whichever socket stayed: the higher identity of a reciprocal seed pair
	// keeps the inbound one.
	for _, proven := range m.seedProvenPeers(connected) {
		if !dialedListed(list, proven) {
			list = append(list, proven)
		}
	}
	return list
}

func dialedListed(list []PeerInfo, want PeerInfo) bool {
	for _, have := range list {
		if have.Identity == want.Identity && have.Endpoint == want.Endpoint {
			return true
		}
	}
	return false
}

// peerListLocked builds the public snapshot without acquiring m.mu. Keeping
// the hidden-identity lookup in the caller prevents an RWMutex read re-entry
// from deadlocking behind a queued writer.
func (m *Manager) peerListLocked(hidden map[string]struct{}, now time.Time) []PeerInfo {
	return m.peerListViewLocked(hidden, now, false)
}

func (m *Manager) peerListViewLocked(hidden map[string]struct{}, now time.Time, operator bool) []PeerInfo {
	list := make([]PeerInfo, 0, len(m.peers))
	for _, p := range m.peers {
		identity := statusPeerIdentity(p)
		_, identityUnlisted := hidden[normalizeIdentity(identity)]
		unlisted := p.unlisted || identityUnlisted
		if unlisted && !operator {
			continue
		}
		list = append(list, peerInfo(p, identity, unlisted, now))
	}
	return list
}

func statusPeerIdentity(peer *MeshPeer) string {
	if peer.IdentityPK == nil {
		return ""
	}
	return fmt.Sprintf("%x", peer.IdentityPK.Compressed())
}

func peerInfo(peer *MeshPeer, identity string, unlisted bool, now time.Time) PeerInfo {
	info := PeerInfo{
		Identity: identity, Endpoint: peer.Endpoint, BondSats: peer.BondSats,
		Version: peer.Version, Unlisted: unlisted, Outbound: peer.Direction == "outbound",
	}
	if !peer.ConnectedAt.IsZero() {
		info.ConnectedAt = peer.ConnectedAt.UTC().Format(time.RFC3339)
		info.UptimeSecs = int(now.Sub(peer.ConnectedAt).Seconds())
	}
	return info
}

// ActivityStats holds mesh-level counters for the status endpoint.
type ActivityStats struct {
	EnvsReceived int64  `json:"envelopes_received"`
	EnvsSent     int64  `json:"envelopes_sent"`
	StartedAt    string `json:"started_at"`
	UptimeSecs   int    `json:"uptime_secs"`
}

// Activity returns mesh activity counters.
func (m *Manager) Activity() ActivityStats {
	return ActivityStats{
		EnvsReceived: m.envsReceived.Load(),
		EnvsSent:     m.envsSent.Load(),
		StartedAt:    m.startedAt.UTC().Format(time.RFC3339),
		UptimeSecs:   int(time.Since(m.startedAt).Seconds()),
	}
}

// IncrReceived bumps the received envelope counter (lock-free).
func (m *Manager) IncrReceived() { m.envsReceived.Add(1) }

// IncrSent bumps the sent envelope counter (lock-free).
func (m *Manager) IncrSent() { m.envsSent.Add(1) }

// IncrSendDropped counts an ordinary data forward skipped because the target
// transport was above its soft backlog bound.
func (m *Manager) IncrSendDropped() { m.sendDropped.Add(1) }

// SendDropped returns the cumulative number of soft-backlog data drops.
func (m *Manager) SendDropped() int64 { return m.sendDropped.Load() }

// SHIPSyncsReceived returns the number of decoded SHIP sync messages handled
// since this manager started. It is primarily useful for mesh health tests.
func (m *Manager) SHIPSyncsReceived() int64 { return m.shipReceived.Load() }

// IncrSHIPSyncDropped counts an inbound SHIP sync message dropped because
// the sending peer exceeded its per-peer SHIP sync budget (see
// ship_rate.go). The connection is not closed for this alone.
func (m *Manager) IncrSHIPSyncDropped() { m.shipSyncDropped.Add(1) }

// SHIPSyncDropped returns the cumulative number of SHIP sync messages
// dropped for exceeding the per-peer SHIP sync rate limit.
func (m *Manager) SHIPSyncDropped() int64 { return m.shipSyncDropped.Load() }

// IncrDedupEviction bumps the gossip dedup-set eviction counter (lock-free).
// Called once per entry evicted from seen or msgSeen when either hits its
// maxSeen cap and is trimmed back to half (see onData and
// evictMsgSeenLocked).
func (m *Manager) IncrDedupEviction() { m.dedupEvictions.Add(1) }

// DedupEvictions returns how many entries have been evicted from the gossip
// dedup set (envelope hash dedup plus message-forward dedup) since this
// node started, cumulative.
func (m *Manager) DedupEvictions() int64 { return m.dedupEvictions.Load() }

// IncrDuplicateArrival bumps the duplicate-arrival counter (lock-free).
// Called once per envelope or message discarded because its dedup key was
// already in seen or msgSeen (onData, onMsgForward, onSlashWarning).
func (m *Manager) IncrDuplicateArrival() { m.duplicateArrivals.Add(1) }

// DuplicateArrivals returns how many envelopes or messages have been
// discarded as already seen since this node started, cumulative.
func (m *Manager) DuplicateArrivals() int64 { return m.duplicateArrivals.Load() }

// IncrCatchupTruncated bumps the catch-up truncation counter (lock-free).
// Called once per onDataResponse where the peer reported more data
// (HasMore) but this node had already used its maxCatchUpRounds budget for
// that peer+topic, so no follow-up request was sent.
func (m *Manager) IncrCatchupTruncated() { m.catchupTruncated.Add(1) }

// CatchupTruncated returns how many catch-up sequences have been cut off at
// the five-round limit (maxCatchUpRounds) while the peer still had more
// data to send, cumulative since this node started.
func (m *Manager) CatchupTruncated() int64 { return m.catchupTruncated.Load() }

// Interests returns declared topic interests for all connected peers.
func (m *Manager) Interests() map[string][]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string][]string, len(m.interests))
	for k, v := range m.interests {
		cp := make([]string, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}
