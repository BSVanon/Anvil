package gossip

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// pendingDeleteMarkers counts the owner's durable delete markers that still
// wait for a co-home (ForEachHomeSetup streams them as Deleted snapshots).
func pendingDeleteMarkers(t *testing.T, boxes *capbox.Store, owner string) int {
	t.Helper()
	count := 0
	if err := boxes.ForEachHomeSetup(owner, func(copy capbox.HomeSetupCopy) error {
		if copy.Deleted {
			count++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

func queueHeld(t *testing.T, boxes *capbox.Store, owner, id string) bool {
	t.Helper()
	held := false
	if err := boxes.ForEachHomeSetup(owner, func(copy capbox.HomeSetupCopy) error {
		if copy.ID == id && !copy.Deleted {
			held = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return held
}

// D3: a co-home without acknowledgements (version 1) retires delete markers
// by a successful write, so purged queues stop counting against the cap.
func TestOlderCoHomeRetiresDeleteMarkersBySuccessfulWrite(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{MaxBoxesPerOwner: 2}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{MaxBoxesPerOwner: 2}, capbox.FeedOptions{})
	target.manager.homeCopyAck.statusVersion = privateHomeProtocolVersion
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(source.identity, target.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Pair(t, source, target, record)
	waitForHomeVersion(t, source.manager, target.identity, privateHomeProtocolVersion)
	waitForMesh(t, 5*time.Second, func() bool { return homeWorkersIdle(source.manager) })
	if source.manager.peerSupportsHomeCopyAck(target.identity) {
		t.Fatal("the older co-home was negotiated as acknowledgement-capable")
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
		waitForMesh(t, 5*time.Second, func() bool { return !queueHeld(t, target.boxes, record.Member, queue.ID) })
	}
	if got := pendingDeleteMarkers(t, source.boxes, record.Member); got != 0 {
		t.Fatalf("delete markers still pending at the source = %d, want 0", got)
	}
	if _, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{}); err != nil {
		t.Fatalf("third create after two purged queues: %v", err)
	}
}
