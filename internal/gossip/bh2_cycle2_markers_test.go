package gossip

import (
	"encoding/hex"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// D6: a node with backup homes off (no private-home registry) still has the
// capbox hook installed; its delete markers must retire at once.
func TestDeleteMarkersRetireWhenBackupHomesOff(t *testing.T) {
	keys := backupHomeKeys(t, 2)
	node := newBH2LimitedNode(t, keys[0], 0, capbox.Options{MaxBoxesPerOwner: 2},
		capbox.FeedOptions{MaxFeedsPerOwner: 2})
	node.manager.SetMessagingPolicy(MessagingPolicy{}) // backup homes off
	owner := hex.EncodeToString(keys[1].PubKey().Compressed())
	for cycle := range 50 {
		queue, _, err := node.boxes.Create(owner, capbox.QueueOptions{})
		if err != nil {
			t.Fatalf("cycle %d create: %v", cycle, err)
		}
		if err := node.boxes.Revoke(owner, queue.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := node.boxes.List(owner); err != nil {
			t.Fatal(err)
		}
		feed, err := node.boxes.CreateFeed(owner, capbox.FeedCreateOptions{})
		if err != nil {
			t.Fatalf("cycle %d create feed: %v", cycle, err)
		}
		if err := node.boxes.DeleteFeed(owner, feed.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := pendingDeleteMarkers(t, node.boxes, owner); got != 0 {
		t.Fatalf("delete markers after 50 cycles with backup homes off = %d, want 0", got)
	}
}
