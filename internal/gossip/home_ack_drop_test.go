package gossip

import (
	"testing"
	"time"
)

// S-3: an acknowledgement made while a co-home is connected but before its
// HomeStatus arrives is held back for that status. When the connection drops
// first, the co-home is recorded as owed, as a failed send records it, so the
// next connection carries the entries.
func TestHomeAckOwedToACoHomeSurvivesItsConnectionDropping(t *testing.T) {
	pair := newHomeAckPair(t, 0)
	source := pair.source.manager
	// The window: connected, connect-time catch-up already ran, no status yet.
	source.mu.Lock()
	peer := source.peers[pair.target.identity]
	peer.privateHomeVersion = 0
	peer.privateHomeStatusOwed = false
	source.mu.Unlock()
	if homePeerOwed(source, pair.target.identity) {
		t.Fatal("the co-home is already owed before the acknowledgement")
	}
	entries := pair.acknowledge(t)
	source.BroadcastHomeAck(pair.recipient, entries)
	if got := pair.sent(); len(got) != 0 {
		t.Fatalf("pages sent before the status = %q, want none", got)
	}
	source.mu.RLock()
	flagged := peer.privateHomeStatusOwed
	source.mu.RUnlock()
	if !flagged {
		t.Fatal("the connected co-home was not flagged status-owed")
	}

	// The connection drops before the co-home's HomeStatus is processed.
	pair.target.manager.Stop()
	waitForBackupPeerState(t, source, pair.target.identity, false)
	source.homePeerMu.RLock()
	_, owed := source.homeOwed[pair.recipient][pair.target.identity]
	source.homePeerMu.RUnlock()
	if !owed {
		t.Fatal("the acknowledgement owed to the dropped co-home left no owed record")
	}

	// The next connection carries the entries.
	pair.target.restartManager(t)
	connectBackupNode(t, pair.target, pair.server)
	waitForMesh(t, 5*time.Second, func() bool { return len(pair.sent()) > 0 })
	for _, page := range pair.sent() {
		if len(page) != len(entries) {
			t.Fatalf("page after the redial = %q, want the %d entries", page, len(entries))
		}
	}
}
