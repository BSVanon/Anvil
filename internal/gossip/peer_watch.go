package gossip

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// peerWatch tracks how long each operator-watched identity (ops.watch_peers)
// has had no live mesh connection. A connection's lastFrameAt dies with the
// connection, so the only per-identity state kept is the time the last
// connection for a watched identity went away. It lives in memory only.
//
// Lock order: Manager.mu, then peerWatch.mu. Nothing takes them the other way.
type peerWatch struct {
	mu      sync.Mutex
	after   time.Duration
	now     func() time.Time
	started time.Time
	ids     []string
	gone    map[string]time.Time
}

// PeerSilenceView is the answer to "which watched peers are silent now".
type PeerSilenceView struct {
	Watched int
	Silent  []string // identity keys, sorted
}

// newPeerWatch builds the watch for ids. self is this node's own identity key
// (empty when unknown): a node never connects to itself, so its own key is
// never watched, and one list can be pasted on every server. It returns nil
// when nothing is left to watch.
func newPeerWatch(ids []string, self string, after time.Duration, now func() time.Time) *peerWatch {
	if now == nil {
		now = time.Now
	}
	self = normalizeIdentity(self)
	seen := make(map[string]struct{}, len(ids))
	var list []string
	for _, id := range ids {
		id = normalizeIdentity(strings.TrimSpace(id))
		if id == "" || id == self {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		list = append(list, id)
	}
	if len(list) == 0 {
		return nil
	}
	sort.Strings(list)
	return &peerWatch{after: after, now: now, started: now(), ids: list, gone: make(map[string]time.Time)}
}

// noteGone records that a socket for identity was detached. It is a no-op for
// an identity that is not watched. Callers hold Manager.mu.
func (w *peerWatch) noteGone(identity string) {
	if w == nil || identity == "" {
		return
	}
	identity = normalizeIdentity(identity)
	for _, id := range w.ids {
		if id == identity {
			w.mu.Lock()
			w.gone[identity] = w.now()
			w.mu.Unlock()
			return
		}
	}
}

// WatchedPeerSilence reports the watched peers (ops.watch_peers) that have had
// no live mesh connection, and no frame, for longer than ops.peer_silence_after.
// ok is false when no peer is watched. The silence clock starts at the later of
// the last time a connection for the identity ended and this manager's start,
// so no peer is silent within the limit of the node's own start.
func (m *Manager) WatchedPeerSilence() (view PeerSilenceView, ok bool) {
	w := m.watch
	if w == nil {
		return PeerSilenceView{}, false
	}
	now := w.now()
	view.Watched = len(w.ids)
	m.mu.RLock()
	defer m.mu.RUnlock()
	// Live means any admitted, open socket for the identity, whatever key it
	// sits under: the compatibility duplicate swap parks a live admitted socket
	// under its connection key while an unadmitted candidate holds the identity.
	live := make(map[string]struct{}, len(m.peers))
	for _, peer := range m.peers {
		if peer.admitted && !peer.closed {
			live[peerIdentity(peer)] = struct{}{}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range w.ids {
		if _, up := live[id]; up {
			continue
		}
		since := w.started
		if gone, seen := w.gone[id]; seen && gone.After(since) {
			since = gone
		}
		if now.Sub(since) > w.after {
			view.Silent = append(view.Silent, id)
		}
	}
	return view, true
}
