package gossip

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/envelope"
)

// The dial-out close path ends in detachPeer (removeMeshPeerWithReason), not in
// the exact-socket or identity removal an inbound socket takes. A connection
// the source dialed to a co-home, flagged status-owed and closed before the
// co-home's HomeStatus is processed, must leave the co-home recorded as owed;
// it fails when the detachPeer hook is removed.
func TestHomeAckOwedToACoHomeSurvivesItsDialedConnectionClosing(t *testing.T) {
	allowLoopbackExchangeDial.Store(true) // the redial goes to a loopback listener
	t.Cleanup(func() { allowLoopbackExchangeDial.Store(false) })
	keys := backupHomeKeys(t, 3)
	pair := &homeAckPair{
		source: newBackupHomeMeshNode(t, keys[0], 0),
		target: newBackupHomeMeshNode(t, keys[1], 0),
	}
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(pair.source.identity, pair.target.identity),
		time.Now(), time.Now().Add(time.Hour))
	pair.recipient = record.Member
	for _, node := range []*backupHomeMeshNode{pair.source, pair.target} {
		if err := node.registry.Apply(t.Context(), record); err != nil {
			t.Fatal(err)
		}
	}
	source, targetID := pair.source.manager, pair.target.identity

	// The source dials the co-home.
	targetServer := httptest.NewServer(pair.target.manager.MeshHandler())
	t.Cleanup(targetServer.Close)
	now := time.Now()
	source.pex.mu.Lock()
	source.pex.candidates[targetID] = &peerCandidate{
		Identity: targetID, URL: "ws" + targetServer.URL[len("http"):],
		Floor: envelope.EgressPublicOK, AdvertisedAt: now,
	}
	candidate := source.pex.candidates[targetID]
	source.pex.mu.Unlock()
	dialCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go source.dialExchangeCandidate(dialCtx, candidate)
	waitForBackupPeerState(t, source, targetID, true)
	waitForHomeVersion(t, source, targetID, privateHomeCopyAckVersion)
	waitForHomeVersion(t, pair.target.manager, pair.source.identity, privateHomeCopyAckVersion)
	waitForMesh(t, 5*time.Second, func() bool { return homeWorkersIdle(source) && homeWorkersIdle(pair.target.manager) })

	// The window: connected, no status yet. The acknowledgement is held back.
	source.mu.Lock()
	peer := source.peers[targetID]
	peer.privateHomeVersion = 0
	peer.privateHomeStatusOwed = false
	source.mu.Unlock()
	if homePeerOwed(source, targetID) {
		t.Fatal("the co-home is already owed before the acknowledgement")
	}
	source.BroadcastHomeAck(pair.recipient, pair.acknowledge(t))
	source.mu.RLock()
	flagged := peer.privateHomeStatusOwed
	source.mu.RUnlock()
	if !flagged {
		t.Fatal("the dialed co-home was not flagged status-owed")
	}

	// The dial-out path closes through removeMeshPeerWithReason when the
	// transport ends (dialExchangeCandidate); close it the same way, at once, so
	// no late HomeStatus from the co-home can clear the flag first.
	source.removeMeshPeerWithReason(peer, "transport_closed")
	waitForBackupPeerState(t, source, targetID, false)
	waitForMesh(t, 5*time.Second, func() bool { return ackOwedTo(source, pair.recipient, targetID) })
}
