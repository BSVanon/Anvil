package gossip

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

type watchClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *watchClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *watchClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

const watchLimit = 15 * time.Minute

func watchKey(t *testing.T, seed byte) (*ec.PrivateKey, string) {
	t.Helper()
	key, _ := ec.PrivateKeyFromBytes([]byte{seed, 7})
	return key, fmt.Sprintf("%x", key.PubKey().Compressed())
}

func watchManager(clock *watchClock, ids ...string) *Manager {
	return NewManager(ManagerConfig{WatchPeers: ids, PeerSilenceAfter: watchLimit, WatchClock: clock.Now})
}

func connectWatched(m *Manager, key *ec.PrivateKey, id string) *MeshPeer {
	peer := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), admitted: true}
	m.mu.Lock()
	m.peers[id] = peer
	m.mu.Unlock()
	return peer
}

func silentNow(t *testing.T, m *Manager) PeerSilenceView {
	t.Helper()
	view, ok := m.WatchedPeerSilence()
	if !ok {
		t.Fatal("WatchedPeerSilence reported no watch")
	}
	return view
}

func TestWatchedPeerConnectedStaysOk(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	key, id := watchKey(t, 1)
	m := watchManager(clock, id)
	connectWatched(m, key, id)
	clock.advance(48 * time.Hour)
	if view := silentNow(t, m); view.Watched != 1 || len(view.Silent) != 0 {
		t.Fatalf("connected peer reported silent: %+v", view)
	}
}

func TestWatchedPeerSilentOnlyPastTheLimitAfterDisconnect(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	key, id := watchKey(t, 2)
	m := watchManager(clock, id)
	peer := connectWatched(m, key, id)
	clock.advance(3 * time.Hour) // connected the whole time
	m.detachPeer(peer, "test_disconnect")

	clock.advance(watchLimit) // exactly the limit: not yet longer than it
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("silent at exactly the limit: %+v", view)
	}
	clock.advance(time.Second)
	view := silentNow(t, m)
	if view.Watched != 1 || len(view.Silent) != 1 || view.Silent[0] != id {
		t.Fatalf("disconnected past the limit: %+v", view)
	}
}

func TestWatchedPeerReconnectingClearsTheSilence(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	key, id := watchKey(t, 3)
	m := watchManager(clock, id)
	peer := connectWatched(m, key, id)
	m.detachPeer(peer, "test_disconnect")
	clock.advance(2 * watchLimit)
	if view := silentNow(t, m); len(view.Silent) != 1 {
		t.Fatalf("not silent before reconnect: %+v", view)
	}
	again := connectWatched(m, key, id)
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("still silent while reconnected: %+v", view)
	}
	// A new drop restarts the clock from the drop, not from the first one.
	m.detachPeer(again, "test_disconnect")
	clock.advance(watchLimit - time.Minute)
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("silence clock was not restarted by the second drop: %+v", view)
	}
	clock.advance(2 * time.Minute)
	if view := silentNow(t, m); len(view.Silent) != 1 {
		t.Fatalf("not silent past the limit after the second drop: %+v", view)
	}
}

func TestWatchedPeerNeverSilentWithinTheLimitOfNodeStart(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	_, id := watchKey(t, 4)
	m := watchManager(clock, id) // never connected since start
	clock.advance(watchLimit)
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("silent within the limit of start: %+v", view)
	}
	clock.advance(time.Second)
	if view := silentNow(t, m); len(view.Silent) != 1 || view.Silent[0] != id {
		t.Fatalf("never-seen peer not silent once the limit passed since start: %+v", view)
	}
}

func TestWatchedPeerLosingADuplicateSocketStaysOk(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	key, id := watchKey(t, 5)
	m := watchManager(clock, id)
	kept := connectWatched(m, key, id)
	loser := &MeshPeer{Peer: &auth.Peer{}, IdentityPK: key.PubKey(), origKey: "dup"}
	m.mu.Lock()
	m.peers["dup"] = loser
	m.mu.Unlock()
	m.detachPeer(loser, "duplicate_connection")
	clock.advance(2 * watchLimit)
	if view := silentNow(t, m); len(view.Silent) != 0 {
		t.Fatalf("a live socket remained but the peer is silent: %+v", view)
	}
	_ = kept
}

func TestUnwatchedPeersAreNeverTracked(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	_, watched := watchKey(t, 6)
	otherKey, other := watchKey(t, 7)
	m := watchManager(clock, watched)
	peer := connectWatched(m, otherKey, other)
	m.detachPeer(peer, "test_disconnect")
	if len(m.watch.gone) != 0 {
		t.Fatalf("recorded an unwatched identity: %v", m.watch.gone)
	}
}

func TestNoWatchListMeansNoWatch(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	for name, ids := range map[string][]string{"nil": nil, "empty": {}, "blank": {"", "  "}} {
		m := watchManager(clock, ids...)
		if view, ok := m.WatchedPeerSilence(); ok || view.Watched != 0 || view.Silent != nil {
			t.Fatalf("%s list: ok=%v view=%+v, want no watch", name, ok, view)
		}
		if m.watch != nil {
			t.Fatalf("%s list allocated watch state", name)
		}
	}
}

func TestWatchListIsNormalizedAndSorted(t *testing.T) {
	clock := &watchClock{now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	_, a := watchKey(t, 8)
	_, b := watchKey(t, 9)
	m := watchManager(clock, strings.ToUpper(b), a, strings.ToUpper(a))
	clock.advance(watchLimit + time.Minute)
	view := silentNow(t, m)
	if view.Watched != 2 || len(view.Silent) != 2 || view.Silent[0] > view.Silent[1] {
		t.Fatalf("watch list not de-duplicated and sorted: %+v", view)
	}
}
