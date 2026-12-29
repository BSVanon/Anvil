package gossip

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BSVanon/Anvil/internal/logaddr"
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

// DefaultConnectionLogMaxBytes is the size at which the connection log file
// is rotated when NewConnectionLog gets no WithMaxFileBytes option.
const DefaultConnectionLogMaxBytes int64 = 8 << 20

// ConnectionLogOption configures NewConnectionLog.
type ConnectionLogOption func(*ConnectionLog)

// WithMaxFileBytes caps the live log file. When the next line would pass the
// cap, the file is renamed to <path>.1 (replacing any older one) and a new
// file starts, so the log holds at most about twice the cap. Zero writes no
// file at all; only the in-memory tail stays. A negative value reads as zero.
func WithMaxFileBytes(n int64) ConnectionLogOption {
	return func(l *ConnectionLog) {
		if n < 0 {
			n = 0
		}
		l.maxFileBytes = n
	}
}

// ConnectionLog appends peer lifecycle events to a durable JSONL file and
// keeps a small in-memory tail for status endpoints.
type ConnectionLog struct {
	path         string
	maxRecent    int
	maxFileBytes int64

	mu           sync.Mutex
	recent       []ConnectionEvent
	fileSize     int64 // bytes in the live file, kept under mu
	rotateWarned bool  // a rotation failure has been logged
	lineWarned   bool  // an event over the cap has been logged
	rotations    int   // completed rotations, for tests
}

func NewConnectionLog(path string, maxRecent int, opts ...ConnectionLogOption) (*ConnectionLog, error) {
	if maxRecent <= 0 {
		maxRecent = 50
	}
	l := &ConnectionLog{path: path, maxRecent: maxRecent, maxFileBytes: DefaultConnectionLogMaxBytes}
	for _, opt := range opts {
		opt(l)
	}
	if l.maxFileBytes == 0 {
		return l, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if info, statErr := f.Stat(); statErr == nil {
		l.fileSize = info.Size()
	}
	_ = f.Close()
	return l, nil
}

// appendFile writes one line to the live file, rotating first when the line
// would pass the cap. It runs under l.mu and never fails the caller: any
// error leaves the in-memory tail as the only record of the event.
func (l *ConnectionLog) appendFile(line []byte) {
	if l.maxFileBytes <= 0 {
		return
	}
	if int64(len(line)) > l.maxFileBytes {
		if !l.lineWarned {
			l.lineWarned = true
			log.Printf("mesh connection log: an event of %d bytes is over mesh.connection_log_max_bytes (%d), so it is not written to the file", len(line), l.maxFileBytes)
		}
		return
	}
	if l.fileSize > 0 && l.fileSize+int64(len(line)) > l.maxFileBytes && !l.rotate() {
		return
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	n, _ := f.Write(line)
	l.fileSize += int64(n)
	_ = f.Close()
}

func (l *ConnectionLog) Record(event ConnectionEvent) {
	endpoint := event.Endpoint
	if event.Direction == "inbound" {
		// Inbound peers supply a socket address, whose host follows the
		// same logging policy as a dial URL's host.
		if _, _, err := net.SplitHostPort(endpoint); err == nil {
			endpoint = (&url.URL{Scheme: "ws", Host: endpoint}).String()
		}
	}
	event.Endpoint = logaddr.URLHost(endpoint)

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

	if line, err := json.Marshal(event); err == nil {
		l.appendFile(append(line, '\n'))
	}

	l.recent = append(l.recent, event)
	if len(l.recent) > l.maxRecent {
		l.recent = append([]ConnectionEvent(nil), l.recent[len(l.recent)-l.maxRecent:]...)
	}
}

// HideIdentity permanently marks retained public history for identity and its
// connection IDs. Recent still returns the operator records.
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
