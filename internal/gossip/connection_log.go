package gossip

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ConnectionEvent is a persistent record of a mesh peer lifecycle transition.
type ConnectionEvent struct {
	Timestamp    string `json:"timestamp"`
	Direction    string `json:"direction,omitempty"`
	Event        string `json:"event"`
	Endpoint     string `json:"endpoint,omitempty"`
	Identity     string `json:"identity,omitempty"`
	BondSats     int    `json:"bond_sats,omitempty"`
	PeerCount    int    `json:"peer_count,omitempty"`
	ConnectedAt  string `json:"connected_at,omitempty"`
	DurationSecs int    `json:"duration_secs,omitempty"`
	Reason       string `json:"reason,omitempty"`
	publicHidden bool
	connectionID uint64
}

// ConnectionLog appends peer lifecycle events to a durable JSONL file and
// keeps a small in-memory tail for status endpoints.
type ConnectionLog struct {
	path      string
	maxRecent int

	mu     sync.Mutex
	recent []ConnectionEvent
}

func NewConnectionLog(path string, maxRecent int) (*ConnectionLog, error) {
	if maxRecent <= 0 {
		maxRecent = 50
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	return &ConnectionLog{path: path, maxRecent: maxRecent}, nil
}

func (l *ConnectionLog) Record(event ConnectionEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !event.publicHidden && event.Identity == "" && event.connectionID != 0 {
		for _, retained := range l.recent {
			if retained.publicHidden && retained.connectionID == event.connectionID {
				event.publicHidden = true
				break
			}
		}
	}
	if event.publicHidden && event.connectionID != 0 {
		for i := range l.recent {
			if l.recent[i].connectionID == event.connectionID {
				l.recent[i].publicHidden = true
			}
		}
	}

	if event.Timestamp == "" {
		event.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}

	line, err := json.Marshal(event)
	if err == nil {
		if f, openErr := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); openErr == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}

	l.recent = append(l.recent, event)
	if len(l.recent) > l.maxRecent {
		l.recent = append([]ConnectionEvent(nil), l.recent[len(l.recent)-l.maxRecent:]...)
	}
}

// HideIdentity permanently marks retained public history for identity and its
// endpoint. Recent still returns the unchanged operator records.
func (l *ConnectionLog) HideIdentity(identity string) {
	if l == nil {
		return
	}
	identity = normalizeIdentity(identity)
	l.mu.Lock()
	defer l.mu.Unlock()
	hiddenConnections := make(map[uint64]struct{})
	for i := range l.recent {
		if normalizeIdentity(l.recent[i].Identity) == identity {
			l.recent[i].publicHidden = true
			if l.recent[i].connectionID != 0 {
				hiddenConnections[l.recent[i].connectionID] = struct{}{}
			}
		}
	}
	for i := range l.recent {
		if _, hidden := hiddenConnections[l.recent[i].connectionID]; hidden {
			l.recent[i].publicHidden = true
		}
	}
}

func (l *ConnectionLog) Recent(limit int) []ConnectionEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit <= 0 || limit > len(l.recent) {
		limit = len(l.recent)
	}
	if limit == 0 {
		return nil
	}
	start := len(l.recent) - limit
	out := make([]ConnectionEvent, limit)
	copy(out, l.recent[start:])
	return out
}

func (m *Manager) recordConnectionEvent(event ConnectionEvent) {
	if m.connLog == nil || event.Event == "" {
		return
	}
	m.presenceMu.RLock()
	defer m.presenceMu.RUnlock()
	if event.Identity != "" && m.knownUnlistedIdentity(event.Identity) {
		event.publicHidden = true
	}
	m.connLog.Record(event)
}

func (m *Manager) RecentConnections(limit int) []ConnectionEvent {
	if m.connLog == nil {
		return nil
	}
	return m.connLog.Recent(limit)
}

// RecentPublicConnections filters privacy per event. RecentConnections keeps
// the unfiltered operator view for the admin API.
func (m *Manager) RecentPublicConnections(limit int) []ConnectionEvent {
	if m == nil || m.connLog == nil {
		return nil
	}
	peerView := m.PublicPeerView()
	if !peerView.PublishTopology {
		return nil
	}
	events := m.connLog.Recent(0)
	publishedConnections := make(map[uint64]bool)
	for _, event := range events {
		if event.connectionID != 0 && event.Identity != "" && !event.publicHidden && peerView.AllowsIdentity(event.Identity) {
			publishedConnections[event.connectionID] = true
		}
	}
	public := events[:0]
	for _, event := range events {
		if event.publicHidden || event.Identity != "" && !peerView.AllowsIdentity(event.Identity) ||
			event.Identity == "" && !publishedConnections[event.connectionID] {
			continue
		}
		// The historical count was recorded from the full operator view and
		// cannot be reconstructed under today's publication policy.
		event.PeerCount = 0
		public = append(public, event)
	}
	if limit > 0 && len(public) > limit {
		public = public[len(public)-limit:]
	}
	return append([]ConnectionEvent(nil), public...)
}

func (m *Manager) notePeerIdentity(identity string) {
	m.mu.RLock()
	peer, ok := m.peers[identity]
	peerCount := len(m.peers)
	m.mu.RUnlock()
	if !ok {
		return
	}
	m.recordConnectionEvent(ConnectionEvent{
		Direction:    peer.Direction,
		Event:        "identified",
		Endpoint:     peer.Endpoint,
		Identity:     identity,
		BondSats:     peer.BondSats,
		PeerCount:    peerCount,
		ConnectedAt:  peer.ConnectedAt.UTC().Format(time.RFC3339),
		connectionID: peer.connectionID,
	})
	m.logLiveDataReady(peerCount)
}

func (m *Manager) disconnectEventForPeer(peer *MeshPeer, reason string, peerCount int) ConnectionEvent {
	event := ConnectionEvent{
		Direction:    peer.Direction,
		Event:        "disconnected",
		Endpoint:     peer.Endpoint,
		PeerCount:    peerCount,
		Reason:       reason,
		connectionID: peer.connectionID,
	}
	if peer.IdentityPK != nil {
		event.Identity = fmt.Sprintf("%x", peer.IdentityPK.Compressed())
	}
	if !peer.ConnectedAt.IsZero() {
		event.ConnectedAt = peer.ConnectedAt.UTC().Format(time.RFC3339)
		event.DurationSecs = int(time.Since(peer.ConnectedAt).Seconds())
	}
	if peer.BondSats > 0 {
		event.BondSats = peer.BondSats
	}
	return event
}

func (m *Manager) logLiveDataReady(peerCount int) {
	if peerCount <= 0 {
		return
	}
	m.logger.Info("receiving live data from peers", "connected_peers", peerCount)
}
