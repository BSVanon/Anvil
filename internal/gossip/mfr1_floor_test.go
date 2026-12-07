package gossip

import (
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
)

// openCoHomePair connects two open-mesh homes of one record and returns them
// with the record and a counter of the frames the first writes.
func openCoHomePair(t *testing.T) (b, c *bh2HomeNode, recordMember string, homes []string, frames *homeFrameCounter) {
	t.Helper()
	keys := backupHomeKeys(t, 4)
	b = newBH2HomeNode(t, 1, keys)
	c = newBH2HomeNode(t, 2, keys)
	sourceID := hex.EncodeToString(keys[0].PubKey().Compressed())
	record := signedExpiringHomeRecord(t, keys[3], sortedHomes(sourceID, b.identity, c.identity),
		time.Now(), time.Now().Add(time.Hour))
	frames = countHomeFrames(b.manager)
	connectBH2Pair(t, b, c, record)
	waitForHomeVersion(t, b.manager, c.identity, privateHomeCopyAckVersion)
	return b, c, record.Member, record.Homes, frames
}

// F5: on an open mesh an unclassified co-home is a public destination, which
// allowPeerSend admits; only the provenance floor keeps a members_only item
// from it. The first copy of a protected item records no debt and sends no
// frame to it.
func TestProtectedFirstCopyIsWithheldFromOpenCoHome(t *testing.T) {
	b, c, member, homes, frames := openCoHomePair(t)
	protected := envelope.EgressMembersOnly
	b.manager.broadcastCapboxHomeItem(member, homes, protected,
		protectedSetupItem(t, member, "open-first", protected))
	time.Sleep(200 * time.Millisecond)
	if got := frames.count(c.identity, string(MsgHomeCopy)); got != 0 {
		t.Fatalf("a protected first copy reached the open co-home in %d frames, want 0", got)
	}
	if got := homeCopyDebtItems(b.manager, c.identity); got != 0 {
		t.Fatalf("debt items recorded for the open co-home = %d, want 0", got)
	}
}

// F5: the same for a catch-up pass over a stored protected setup.
func TestProtectedCatchUpIsWithheldFromOpenCoHome(t *testing.T) {
	b, c, member, _, frames := openCoHomePair(t)
	setup := liveQueueSetup(t, member)
	setup.EgressFloor = envelope.EgressMembersOnly
	if applied, err := b.boxes.ApplyHomeSetup(setup); err != nil || !applied {
		t.Fatalf("store the protected setup: applied=%t err=%v", applied, err)
	}
	target, ok := b.manager.targetForIdentity(c.identity)
	if !ok {
		t.Fatal("the open co-home is not connected")
	}
	claim, found, err := b.manager.messagingPolicySnapshot().PrivateHomes.Current(member)
	if err != nil || !found {
		t.Fatalf("no current record: found=%t err=%v", found, err)
	}
	if err := b.manager.announceCapboxHomeCopies(target, nil, claim); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := frames.count(c.identity, string(MsgHomeCopy)); got != 0 {
		t.Fatalf("a protected setup reached the open co-home in %d frames, want 0", got)
	}
	if got := homeCopyDebtItems(b.manager, c.identity); got != 0 {
		t.Fatalf("debt items recorded for the open co-home = %d, want 0", got)
	}
}

func statusFrame(t *testing.T, version int) []byte {
	t.Helper()
	raw, err := json.Marshal(HomeStatusPayload{Version: version})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// F6: a malformed version-0 status is dropped on receipt; it neither raises
// the peer's version nor clears the owed-status flag.
func TestVersionZeroStatusKeepsStatusOwed(t *testing.T) {
	b, c, _, _, _ := openCoHomePair(t)
	waitForMesh(t, 5*time.Second, func() bool { return bh2HomesSettled(b, c) })
	b.manager.mu.Lock()
	peer := b.manager.peers[c.identity]
	peer.privateHomeVersion = 0
	peer.privateHomeStatusOwed = true
	b.manager.mu.Unlock()
	if err := b.manager.onHomeStatus(c.identity, statusFrame(t, 0)); err != nil {
		t.Fatal(err)
	}
	b.manager.mu.RLock()
	defer b.manager.mu.RUnlock()
	if !peer.privateHomeStatusOwed || peer.privateHomeVersion != 0 {
		t.Fatalf("a version-0 status changed the peer: owed=%t version=%d", peer.privateHomeStatusOwed,
			peer.privateHomeVersion)
	}
}

// F8 (D4 follow-up branch): a co-home written to in its handshake window is
// owed a status. When that status lands while the connect-time worker is still
// running (after its first write), the worker is told to run one more pass
// rather than a second worker being started.
func TestStatusLandingDuringRunningWorkerSchedulesFollowUp(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	a := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	b := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, capbox.FeedOptions{})
	c := newBH2LimitedNode(t, keys[2], 0, capbox.Options{}, capbox.FeedOptions{})
	record := signedExpiringHomeRecord(t, keys[3], sortedHomes(a.identity, b.identity, c.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Triangle(t, a, b, c, record)
	waitForMesh(t, 5*time.Second, func() bool { return bh2HomesSettled(a, b, c) })
	frames := countHomeFrames(b.manager)

	b.manager.mu.Lock()
	peer := b.manager.peers[c.identity]
	peer.privateHomeVersion = 0
	peer.privateHomeCatchUpStarted = true
	peer.privateHomeStatusOwed = true
	b.manager.mu.Unlock()
	running := &homeCatchUpWorker{peer: peer.Peer, cancel: func() {}, done: make(chan struct{})}
	b.manager.homeWorkerMu.Lock()
	b.manager.homeWorkers[c.identity] = running
	b.manager.homeWorkerMu.Unlock()
	t.Cleanup(func() {
		b.manager.homeWorkerMu.Lock()
		delete(b.manager.homeWorkers, c.identity)
		b.manager.homeWorkerMu.Unlock()
	})

	if err := b.manager.onHomeStatus(c.identity, statusFrame(t, privateHomeCopyAckVersion)); err != nil {
		t.Fatal(err)
	}
	b.manager.homeWorkerMu.Lock()
	followUp, same := running.followUp, b.manager.homeWorkers[c.identity] == running
	b.manager.homeWorkerMu.Unlock()
	if !followUp {
		t.Fatal("the running worker was not told to run a follow-up pass")
	}
	if !same {
		t.Fatal("a second worker replaced the running one")
	}
	if got := frames.count(c.identity, bareHomeStatus); got != 0 {
		t.Fatalf("a second catch-up started (%d status frames), want only the follow-up flag", got)
	}
}
