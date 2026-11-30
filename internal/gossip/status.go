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
}

// PeerList returns information about all connected mesh peers.
func (m *Manager) PeerList() []PeerInfo {
	hidden := m.unlistedIdentitySnapshot()
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.peerListLocked(hidden, time.Now())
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

// peerListLocked builds the public snapshot without acquiring m.mu. Keeping
// the hidden-identity lookup in the caller prevents an RWMutex read re-entry
// from deadlocking behind a queued writer.
func (m *Manager) peerListLocked(hidden map[string]struct{}, now time.Time) []PeerInfo {
	return m.peerListViewLocked(hidden, now, false)
}

func (m *Manager) peerListViewLocked(hidden map[string]struct{}, now time.Time, operator bool) []PeerInfo {
	list := make([]PeerInfo, 0, len(m.peers))
	for _, p := range m.peers {
		identity := ""
		if p.IdentityPK != nil {
			identity = fmt.Sprintf("%x", p.IdentityPK.Compressed())
		}
		_, identityUnlisted := hidden[normalizeIdentity(identity)]
		unlisted := p.unlisted || identityUnlisted
		if unlisted && !operator {
			continue
		}
		info := PeerInfo{Endpoint: p.Endpoint, BondSats: p.BondSats, Version: p.Version, Unlisted: unlisted}
		info.Identity = identity
		if !p.ConnectedAt.IsZero() {
			info.ConnectedAt = p.ConnectedAt.UTC().Format(time.RFC3339)
			info.UptimeSecs = int(now.Sub(p.ConnectedAt).Seconds())
		}
		list = append(list, info)
	}
	return list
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
