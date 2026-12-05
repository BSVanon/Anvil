package gossip

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
)

// mintQueueSetupFrame builds a home-copy frame carrying one new queue setup
// for owner, minted in a store that is not part of the mesh.
func mintQueueSetupFrame(t *testing.T, owner string) ([]byte, string) {
	t.Helper()
	mint, err := capbox.Open(filepath.Join(t.TempDir(), "mint"), capbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mint.Close() })
	var setup capbox.HomeSetupCopy
	mint.SetHomeHook(func(event capbox.HomeEvent) {
		if event.Setup != nil {
			setup = *event.Setup
		}
	})
	if _, _, err := mint.Create(owner, capbox.QueueOptions{}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(homeSetupWire{Setup: setup, EgressFloor: envelope.EgressPublicOK})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := json.Marshal(HomeCopyPayload{Items: []HomeCopyItem{{Family: HomeCopyQueueSetup, Data: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	return frame, setup.ID
}

// D4: a copy applied after a co-home connects but before its HomeStatus
// arrives is owed to it; the status starts one catch-up even though the
// connect-time catch-up already ran.
func TestCopyAppliedBeforeHomeStatusReachesCoHomeWhenStatusArrives(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	a := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	b := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, capbox.FeedOptions{})
	c := newBH2LimitedNode(t, keys[2], 0, capbox.Options{}, capbox.FeedOptions{})
	record := signedExpiringHomeRecord(t, keys[3], sortedHomes(a.identity, b.identity, c.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Triangle(t, a, b, c, record)
	waitForMesh(t, 5*time.Second, func() bool { return bh2HomesSettled(a, b, c) })

	// Force the ordering: B's connection to C is back in the handshake window
	// (no HomeStatus yet) after its connect-time catch-up already ran.
	b.manager.mu.Lock()
	peer := b.manager.peers[c.identity]
	peer.privateHomeVersion = 0
	started := peer.privateHomeCatchUpStarted
	b.manager.mu.Unlock()
	if !started {
		t.Fatal("the connect-time catch-up to C did not run")
	}
	frame, queueID := mintQueueSetupFrame(t, record.Member)
	if err := b.manager.onHomeCopy(a.identity, frame); err != nil {
		t.Fatal(err)
	}
	if !queueHeld(t, b.boxes, record.Member, queueID) {
		t.Fatal("B did not apply the copy")
	}
	if queueHeld(t, c.boxes, record.Member, queueID) {
		t.Fatal("C received the copy before its status arrived; the ordering was not forced")
	}
	status, err := json.Marshal(HomeStatusPayload{Version: privateHomeCopyAckVersion})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.manager.onHomeStatus(c.identity, status); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool { return queueHeld(t, c.boxes, record.Member, queueID) })
}
