package gossip

import (
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/capbox"
)

// D1: a retry runs a catch-up only while the peer still owes something.
func TestAcknowledgedHomesStartNoRetryCatchUp(t *testing.T) {
	keys := backupHomeKeys(t, 3)
	source := newBH2LimitedNode(t, keys[0], 0, capbox.Options{}, capbox.FeedOptions{})
	target := newBH2LimitedNode(t, keys[1], 0, capbox.Options{}, capbox.FeedOptions{})
	const retryBase = 20 * time.Millisecond
	source.manager.homeCopyAck.retryBase = retryBase
	target.manager.homeCopyAck.retryBase = retryBase
	sourceFrames := countHomeFrames(source.manager)
	targetFrames := countHomeFrames(target.manager)
	record := signedExpiringHomeRecord(t, keys[2], sortedHomes(source.identity, target.identity),
		time.Now(), time.Now().Add(time.Hour))
	connectBH2Pair(t, source, target, record)
	waitForHomeVersion(t, source.manager, target.identity, privateHomeCopyAckVersion)
	waitForHomeVersion(t, target.manager, source.identity, privateHomeCopyAckVersion)

	for range 3 {
		if _, _, err := source.boxes.Create(record.Member, capbox.QueueOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	feed, err := source.boxes.CreateFeed(record.Member, capbox.FeedCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.boxes.PostToFeed(record.Member, feed.ID, []byte("post")); err != nil {
		t.Fatal(err)
	}
	waitForMesh(t, 5*time.Second, func() bool {
		queues, listErr := target.boxes.List(record.Member)
		return listErr == nil && len(queues) == 3 &&
			homeCopyDebtItems(source.manager, target.identity) == 0 &&
			homeCopyDebtItems(target.manager, source.identity) == 0 &&
			homeWorkersIdle(source.manager) && homeWorkersIdle(target.manager)
	})
	before := sourceFrames.count(target.identity, bareHomeStatus) +
		targetFrames.count(source.identity, bareHomeStatus)

	// Thirty retry periods: the old timer re-ran a full catch-up every period.
	time.Sleep(30 * retryBase)
	after := sourceFrames.count(target.identity, bareHomeStatus) +
		targetFrames.count(source.identity, bareHomeStatus)
	if after != before {
		t.Fatalf("catch-up passes with nothing owed = %d, want 0", after-before)
	}
	if homeCopyAckForPeer := source.manager.homeCopyAckForPeer(target.identity); homeCopyAckForPeer {
		t.Fatal("source still holds debt after every item was acknowledged")
	}
}
