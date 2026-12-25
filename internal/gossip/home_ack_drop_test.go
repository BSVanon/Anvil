package gossip

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// An acknowledgement made while a co-home is connected but before its
// HomeStatus arrives is held back for that status. When the connection drops
// first, the co-home is recorded as owed, as a failed send records it, so the
// next connection carries the entries.
func TestHomeAckOwedToACoHomeSurvivesItsConnectionDropping(t *testing.T) {
	allowLoopbackExchangeDial.Store(true) // the redial goes to a loopback listener
	t.Cleanup(func() { allowLoopbackExchangeDial.Store(false) })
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
	if _, retained := source.backupHomePeerSnapshot()[pair.target.identity]; retained {
		t.Fatal("the connected co-home is already a retained backup home before it is owed")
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

	// The connection drops before the co-home's HomeStatus is processed. The
	// close hook runs after the peer table's lock is released, so the owed
	// record is polled for, not read once the peer is gone.
	pair.target.manager.Stop()
	waitForBackupPeerState(t, source, pair.target.identity, false)
	waitForMesh(t, 5*time.Second, func() bool { return ackOwedTo(source, pair.recipient, pair.target.identity) })

	// The owed record is what makes the source redial the co-home: the dial
	// goes out on its own, the entries ride that connection, and the co-home is
	// among the retained backup homes only because of the record.
	pair.target.restartManager(t)
	targetServer := httptest.NewServer(pair.target.manager.MeshHandler())
	t.Cleanup(targetServer.Close)
	now := time.Now()
	source.pex.mu.Lock()
	source.pex.candidates[pair.target.identity] = &peerCandidate{
		Identity: pair.target.identity, URL: "ws" + targetServer.URL[len("http"):],
		Floor: envelope.EgressPublicOK, AdvertisedAt: now,
	}
	source.pex.mu.Unlock()
	selected := source.exchangeCandidates(now)
	if _, retained := source.backupHomePeerSnapshot()[pair.target.identity]; !retained {
		t.Fatal("the owed co-home is not among the backup homes the source redials")
	}
	if len(selected) != 1 || selected[0].Identity != pair.target.identity {
		t.Fatalf("redial selection = %+v, want the owed co-home", selected)
	}
	dialCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go source.dialExchangeCandidate(dialCtx, selected[0])
	waitForMesh(t, 5*time.Second, func() bool { return len(pair.sent()) > 0 })
	for _, page := range pair.sent() {
		if len(page) != len(entries) {
			t.Fatalf("page after the redial = %q, want the %d entries", page, len(entries))
		}
	}
}

// ackOwedTo reports whether manager records identity as owed the
// acknowledgements of recipient.
func ackOwedTo(manager *Manager, recipient, identity string) bool {
	manager.homePeerMu.RLock()
	defer manager.homePeerMu.RUnlock()
	_, owed := manager.homeOwed[recipient][identity]
	return owed
}
