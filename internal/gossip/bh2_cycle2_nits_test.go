package gossip

import (
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/messaging"
)

// D13 / B7 sibling: a captured public-class peer named as a home gets no
// home-copy frame from a catch-up, protected or not; the open-peer variant
// (TestProtectedStoredQueueCatchUpSendsNoFrameToPublicHome) keeps the control
// that shows the catch-up path running.
func TestProtectedStoredQueueCatchUpSendsNoFrameToPublicClassHome(t *testing.T) {
	closed, public, thirdID := closedHomeWithPublicClass(t)
	frames := countHomeFrames(closed.manager)
	owner := backupHomeKeys(t, 1)[0]
	record := applyBackupClaim(t, closed, owner, []string{closed.identity, public.identity, thirdID})
	protected := messaging.HomeMessageCopy{Message: messaging.Message{
		MessageID: "protected-queue-copy", Sender: "queue:00112233445566778899aabbccddeeff",
		Recipient: record.Member, MessageBox: "inbox", Body: "opaque", Timestamp: time.Now().Unix(),
	}, AttestedBy: "local", EgressFloor: envelope.EgressMembersOnly}
	control := protected
	control.MessageID, control.Body, control.EgressFloor = "public-queue-control", "control", envelope.EgressPublicOK
	for _, copy := range []messaging.HomeMessageCopy{protected, control} {
		if stored, err := closed.store.DeliverHomeQueueCopy(copy); err != nil || !stored {
			t.Fatalf("store %s: stored=%v err=%v", copy.MessageID, stored, err)
		}
	}
	peer, ok := closed.manager.targetForIdentity(public.identity)
	if !ok {
		t.Fatal("public-class target is not connected")
	}
	if err := closed.manager.announcePrivateHomeCopies(peer, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if got := frames.count(public.identity, string(MsgHomeCopy)); got != 0 {
		t.Fatalf("catch-up wrote %d home-copy frames to the public-class home, want 0", got)
	}
	if got := homeCopyDebtItems(closed.manager, public.identity); got != 0 {
		t.Fatalf("catch-up recorded %d debt items for the public-class home, want 0", got)
	}
	for _, id := range []string{protected.MessageID, control.MessageID} {
		if _, found, err := public.store.HomeMessageCopyByID(record.Member, id); err != nil || found {
			t.Fatalf("public-class home holds %s: found=%v err=%v", id, found, err)
		}
	}
}

func expectFeedBodies(t *testing.T, node *bh2HomeNode, owner, feed string, want []string) {
	t.Helper()
	if got := feedPostBodies(t, node.boxes, owner, feed); !slices.Equal(got, want) {
		t.Fatalf("posts at %s = %v, want %v", node.identity[:8], got, want)
	}
}

// D13 / B2 over the mesh: the retained set converges between live homes once
// the feed trims, and a home that connects later catches up with the trimmed
// set only.
func TestTrimmedFeedConvergesOverMeshAndLateHomeCatchesUp(t *testing.T) {
	keys := backupHomeKeys(t, 4)
	feeds := capbox.FeedOptions{MaxPostsPerFeed: 2}
	a := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, feeds)
	b := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, feeds)
	c := newBH2LimitedNode(t, keys[2], 0, capbox.Options{}, feeds)
	record := signedExpiringHomeRecord(t, keys[3], sortedHomes(a.identity, b.identity, c.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Pair(t, a, b, record)
	waitForHomeVersion(t, a.manager, b.identity, privateHomeCopyAckVersion)
	waitForHomeVersion(t, b.manager, a.identity, privateHomeCopyAckVersion)

	feed, err := a.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"one", "two", "three"} {
		if _, err := a.boxes.PostToFeed(record.Member, feed.ID, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"two", "three"}
	waitForMesh(t, 5*time.Second, func() bool {
		return slices.Equal(feedPostBodies(t, b.boxes, record.Member, feed.ID), want) && bh2HomesSettled(a, b)
	})
	expectFeedBodies(t, a, record.Member, feed.ID, want)
	expectFeedBodies(t, b, record.Member, feed.ID, want)

	if err := c.registry.Apply(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.manager.MeshHandler())
	t.Cleanup(server.Close)
	connectBackupNode(t, c.backupHomeMeshNode, server)
	waitForBackupPeerState(t, a.manager, c.identity, true)
	waitForHomeVersion(t, a.manager, c.identity, privateHomeCopyAckVersion)
	waitForMesh(t, 5*time.Second, func() bool {
		return slices.Equal(feedPostBodies(t, c.boxes, record.Member, feed.ID), want) && bh2HomesSettled(a, b, c)
	})
	expectFeedBodies(t, c, record.Member, feed.ID, want)
}

// D13 / B5 over the mesh: with acknowledgement-capable co-homes, a deleted
// queue's marker retires once the co-home acknowledges the delete, so purged
// queues never fill the owner's box cap.
func TestDeleteMarkersRetireAfterCoHomeAcksOverMesh(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{MaxBoxesPerOwner: 2}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{MaxBoxesPerOwner: 2}, capbox.FeedOptions{})
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(source.identity, target.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Pair(t, source, target, record)
	waitForHomeVersion(t, source.manager, target.identity, privateHomeCopyAckVersion)
	waitForHomeVersion(t, target.manager, source.identity, privateHomeCopyAckVersion)
	if !source.manager.peerSupportsHomeCopyAck(target.identity) {
		t.Fatal("the co-home was not negotiated as acknowledgement-capable")
	}

	for cycle := range 2 {
		queue, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{})
		if err != nil {
			t.Fatalf("cycle %d create: %v", cycle, err)
		}
		waitForMesh(t, 5*time.Second, func() bool { return queueHeld(t, target.boxes, record.Member, queue.ID) })
		if err := source.boxes.Revoke(record.Member, queue.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := source.boxes.List(record.Member); err != nil { // purges the revoked queue
			t.Fatal(err)
		}
		waitForMesh(t, 5*time.Second, func() bool {
			return !queueHeld(t, target.boxes, record.Member, queue.ID) &&
				pendingDeleteMarkers(t, source.boxes, record.Member) == 0 &&
				pendingDeleteMarkers(t, target.boxes, record.Member) == 0 && bh2HomesSettled(source, target)
		})
	}
	if _, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{}); err != nil {
		t.Fatalf("third create after two purged queues: %v", err)
	}
}
