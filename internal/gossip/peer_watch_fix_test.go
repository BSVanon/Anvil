package gossip

import (
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
)

func watchStart() *watchClock {
	return &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
}

// The node's own key is never watched, so one list can be pasted on every server.
func TestWatchNeverWatchesThisNodesOwnKey(t *testing.T) {
	clock := watchStart()
	selfKey, self := watchKey(t, 20)
	_, other := watchKey(t, 21)
	m := NewManager(ManagerConfig{
		IdentityKey: selfKey, WatchPeers: []string{self, other},
		PeerSilenceAfter: watchLimit, WatchClock: clock.Now,
	})
	t.Cleanup(m.Stop)
	clock.advance(watchLimit + time.Second)
	view := silentNow(t, m)
	if view.Watched != 1 || len(view.Silent) != 1 || view.Silent[0] != other {
		t.Fatalf("watching [self, other]: %+v, want only the other peer watched and silent", view)
	}
	onlySelf := NewManager(ManagerConfig{IdentityKey: selfKey, WatchPeers: []string{self}, PeerSilenceAfter: watchLimit, WatchClock: clock.Now})
	t.Cleanup(onlySelf.Stop)
	if _, ok := onlySelf.WatchedPeerSilence(); ok || onlySelf.watch != nil {
		t.Fatal("a list holding only this node's key must watch nothing")
	}
}

// Stop replaces the peer map without the usual detach, so it must record the
// disconnect itself or every long-connected watched peer would read silent.
func TestWatchAfterStopNoPeerReadsSilent(t *testing.T) {
	clock := watchStart()
	key, id := watchKey(t, 22)
	m := watchManager(clock, id)
	connectWatched(m, key, id)
	clock.advance(3 * time.Hour)
	m.Stop()
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("silent right after Stop: %+v", view)
	}
	clock.advance(watchLimit + time.Second)
	if view := silentNow(t, m); len(view.Silent) != 1 {
		t.Fatalf("a peer that stays gone must read silent once the limit passes: %+v", view)
	}
}

// A socket that connected but was never admitted (half-open, refused or still
// handshaking) is not live: a watched peer holding only that reads silent.
func TestWatchConnectedNeverAdmittedSocketIsNotLive(t *testing.T) {
	clock := watchStart()
	key, id := watchKey(t, 23)
	m := watchManager(clock, id)
	m.mu.Lock()
	m.peers[id] = &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), origKey: "inbound-1"}
	m.mu.Unlock()
	clock.advance(watchLimit - time.Second)
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("silent inside the limit: %+v", view)
	}
	clock.advance(2 * time.Second)
	if view := silentNow(t, m); len(view.Silent) != 1 {
		t.Fatalf("an unadmitted socket counted as live: %+v", view)
	}
}

func TestWatchClosedSocketIsNotLive(t *testing.T) {
	clock := watchStart()
	key, id := watchKey(t, 24)
	m := watchManager(clock, id)
	peer := connectWatched(m, key, id)
	m.mu.Lock()
	peer.closed = true
	m.mu.Unlock()
	clock.advance(watchLimit + time.Second)
	if view := silentNow(t, m); len(view.Silent) != 1 {
		t.Fatalf("a closed socket counted as live: %+v", view)
	}
}

// Drives the real bind path for the compatibility duplicate swap
// (dupconn.go, the not-yet-negotiated branch): the unadmitted candidate takes
// the identity key and the live admitted socket moves to its connection key.
func TestWatchCompatibilityDuplicateSwapIsNotSilent(t *testing.T) {
	clock := watchStart()
	remote, id := watchKey(t, 25)
	m := watchManager(clock, id)
	m.connLog = &ConnectionLog{maxRecent: 10}
	m.localIdentity = "00" // lower local identity prefers its outbound dial
	existing := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: remote.PubKey(), Direction: "inbound", origKey: "existing", admitted: true}
	candidate := &MeshPeer{Peer: &auth.Peer{}, Direction: "outbound", origKey: "candidate"}
	m.mu.Lock()
	m.peers[id] = existing
	m.peers[candidate.origKey] = candidate
	m.mu.Unlock()
	clock.advance(2 * watchLimit) // connected the whole time, no earlier drop

	if _, err := m.bindPeerIdentity(candidate, remote.PubKey(), true, nil); err != nil {
		t.Fatalf("bind: %v", err)
	}
	m.mu.RLock()
	swapped := m.peers[id] == candidate && m.peers[existing.origKey] == existing && !candidate.admitted && !existing.closed
	m.mu.RUnlock()
	if !swapped {
		t.Fatalf("fixture error: the compatibility swap did not happen: %v", m.peers)
	}
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("a live admitted socket exists but the peer reads silent: %+v", view)
	}
	// Once the candidate is admitted and the old socket is the one that drops,
	// the peer is still live through the candidate.
	m.mu.Lock()
	candidate.admitted = true
	m.mu.Unlock()
	m.detachPeer(existing, "test_disconnect")
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("silent while the admitted candidate is live: %+v", view)
	}
}

func TestWatchedPeerCountExcludesDuplicatesAndSelfWithManyKeys(t *testing.T) {
	clock := watchStart()
	selfKey, self := watchKey(t, 30)
	ids := []string{self, self}
	for i := 0; i < 5; i++ {
		_, id := watchKey(t, byte(40+i))
		ids = append(ids, id, id)
	}
	m := NewManager(ManagerConfig{IdentityKey: selfKey, WatchPeers: ids, PeerSilenceAfter: watchLimit, WatchClock: clock.Now})
	t.Cleanup(m.Stop)
	if view := silentNow(t, m); view.Watched != 5 {
		t.Fatalf("watched = %d, want 5", view.Watched)
	}
}
